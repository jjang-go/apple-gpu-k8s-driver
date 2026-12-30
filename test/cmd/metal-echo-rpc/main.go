package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/metal"
)

// E2E 검증용 경량 백엔드: 실제 macOS Metal 디바이스 정보를 TCP 연결마다 JSON 한 줄로 응답한다.
func main() {
	host := flag.String("H", "127.0.0.1", "바인딩 호스트")
	port := flag.Int("p", 0, "바인딩 포트")
	flag.Parse()

	info, err := metal.NewSystemProvider().DeviceInfo()
	if err != nil {
		log.Fatalf("Metal 디바이스 조회 실패: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"name":                        info.Name,
		"registryID":                  info.RegistryID,
		"hasUnifiedMemory":            info.HasUnifiedMemory,
		"recommendedMaxWorkingSetMiB": info.RecommendedMaxWorkingSetMiB(),
	})
	if err != nil {
		log.Fatalf("JSON 직렬화 실패: %v", err)
	}
	payload = append(payload, '\n')

	addr := fmt.Sprintf("%s:%d", *host, *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("TCP 리슨 실패(%s): %v", addr, err)
	}
	defer ln.Close()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_, _ = c.Write(payload)
		}(conn)
	}
}
