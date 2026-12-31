package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/api"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/dra"
)

var (
	version = "dev"
	commit  = "none"
)

func versionString() string {
	return fmt.Sprintf("apple-gpu-dra-driver %s (%s)", version, commit)
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func main() {
	klog.InitFlags(nil)

	var (
		driverName        = flag.String("driver-name", envOrDefault("DRIVER_NAME", dra.DefaultDriverName), "DRA 드라이버 이름")
		nodeName          = flag.String("node-name", os.Getenv("NODE_NAME"), "현재 Kubernetes 노드 이름")
		podUID            = flag.String("pod-uid", os.Getenv("POD_UID"), "롤링 업데이트용 Pod UID")
		hostdEndpoint     = flag.String("hostd-endpoint", os.Getenv("HOSTD_ENDPOINT"), "apple-gpu-hostd URL (비우면 자동 탐지)")
		adminToken        = flag.String("admin-token", os.Getenv("APPLE_GPU_ADMIN_TOKEN"), "apple-gpu-hostd Bearer 토큰")
		cdiRoot           = flag.String("cdi-root", envOrDefault("CDI_ROOT", "/var/run/cdi"), "CDI 스펙 디렉터리")
		registrarDir      = flag.String("kubelet-registrar-dir", envOrDefault("KUBELET_REGISTRAR_DIRECTORY_PATH", "/var/lib/kubelet/plugins_registry"), "kubelet 플러그인 등록 디렉터리")
		pluginsDir        = flag.String("kubelet-plugins-dir", envOrDefault("KUBELET_PLUGINS_DIRECTORY_PATH", "/var/lib/kubelet/plugins"), "kubelet 플러그인 데이터 디렉터리")
		kubeconfigPath    = flag.String("kubeconfig", os.Getenv("KUBECONFIG"), "클러스터 외부 실행 시 kubeconfig 경로")
		reconcileInterval = flag.Duration("reconcile-interval", envDurationOrDefault("RECONCILE_INTERVAL", 5*time.Minute), "리스 갱신 및 ResourceSlice 동기화 주기")
		printVersion      = flag.Bool("version", false, "버전 정보를 출력하고 종료")
	)
	flag.Parse()

	if *printVersion {
		fmt.Println(versionString())
		return
	}

	if *nodeName == "" {
		klog.Fatal("NODE_NAME 또는 --node-name이 필요합니다")
	}
	klog.Infof("%s 시작", versionString())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)

	restCfg, err := buildRESTConfig(*kubeconfigPath)
	if err != nil {
		klog.Fatalf("Kubernetes 설정 로드 실패: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		klog.Fatalf("Kubernetes 클라이언트 생성 실패: %v", err)
	}

	resolvedEndpoint, err := api.ProbeEndpoint(runCtx, *hostdEndpoint, api.DefaultEndpointCandidates)
	if err != nil {
		klog.Fatalf("hostd 엔드포인트 확인 실패: %v", err)
	}
	klog.Infof("연결된 apple-gpu-hostd: %s", resolvedEndpoint)

	hostClient := api.NewClient(resolvedEndpoint, *adminToken, nil)
	devInfo, err := hostClient.DeviceInfo(runCtx)
	if err != nil {
		klog.Fatalf("hostd 디바이스 정보 조회 실패: %v", err)
	}

	cdiWriter, err := dra.NewCDIWriter(*cdiRoot, *driverName)
	if err != nil {
		klog.Fatalf("CDI 작성기 초기화 실패: %v", err)
	}

	driver := dra.NewDriver(*driverName, hostClient, cdiWriter, func(fatalErr error) {
		cancelRun(fatalErr)
	})

	// 기동 시 클러스터 활성 ResourceClaim과 대조해 호스트 고아 리스를 정리한다.
	if active, err := listActiveClaims(runCtx, clientset, *driverName, *nodeName); err != nil {
		klog.Warningf("활성 ResourceClaim 조회 실패(고아 리스 정리 건너뜀): %v", err)
	} else if cleaned, err := driver.ReconcileOrphans(runCtx, active); err != nil {
		klog.Warningf("고아 리스 정리 중 일부 오류: %v", err)
	} else if cleaned > 0 {
		klog.Infof("고아 리스 %d건 정리 완료", cleaned)
	}

	pluginDataDir := filepath.Join(*pluginsDir, *driverName)
	if err := os.MkdirAll(pluginDataDir, 0o750); err != nil {
		klog.Fatalf("플러그인 데이터 디렉터리 생성 실패(%s): %v", pluginDataDir, err)
	}

	opts := []kubeletplugin.Option{
		kubeletplugin.KubeClient(clientset),
		kubeletplugin.NodeName(*nodeName),
		kubeletplugin.DriverName(*driverName),
		kubeletplugin.RegistrarDirectoryPath(*registrarDir),
		kubeletplugin.PluginDataDirectoryPath(pluginDataDir),
	}
	if *podUID != "" {
		opts = append(opts, kubeletplugin.RollingUpdate(types.UID(*podUID)))
	}

	helper, err := kubeletplugin.Start(runCtx, driver, opts...)
	if err != nil {
		klog.Fatalf("DRA kubeletplugin 시작 실패: %v", err)
	}
	defer helper.Stop()

	resources := dra.BuildDriverResources(*nodeName, devInfo)
	if err := helper.PublishResources(runCtx, resources); err != nil {
		klog.Fatalf("ResourceSlice 게시 실패: %v", err)
	}
	klog.Infof("ResourceSlice 게시 완료: node=%s model=%q recommendedMiB=%d",
		*nodeName, devInfo.Name, devInfo.RecommendedMaxWorkingSetMiB)

	if *reconcileInterval > 0 {
		ticker := time.NewTicker(*reconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				klog.Infof("DRA 드라이버 종료: %v", context.Cause(runCtx))
				return
			case <-ticker.C:
				if err := driver.RenewLeases(runCtx); err != nil {
					klog.Warningf("리스 갱신 오류: %v", err)
				}
				if latest, err := hostClient.DeviceInfo(runCtx); err == nil {
					if err := helper.PublishResources(runCtx, dra.BuildDriverResources(*nodeName, latest)); err != nil {
						klog.Warningf("ResourceSlice 갱신 오류: %v", err)
					}
				}
			}
		}
	}

	<-runCtx.Done()
	klog.Infof("DRA 드라이버 종료: %v", context.Cause(runCtx))
}

func buildRESTConfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	}
	return rest.InClusterConfig()
}

func listActiveClaims(ctx context.Context, clientset kubernetes.Interface, driverName, nodeName string) (map[string]struct{}, error) {
	list, err := clientset.ResourceV1().ResourceClaims("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	active := make(map[string]struct{})
	for i := range list.Items {
		claim := &list.Items[i]
		if claim.DeletionTimestamp != nil || claim.Status.Allocation == nil {
			continue
		}
		for _, res := range claim.Status.Allocation.Devices.Results {
			if res.Driver == driverName && res.Pool == nodeName {
				active[string(claim.UID)] = struct{}{}
				break
			}
		}
	}
	return active, nil
}
