package main

import (
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"

	qrcode "github.com/skip2/go-qrcode"
)

//go:embed static
var staticFS embed.FS

// lanIP 枚举非回环网卡的第一个 IPv4 地址，作为局域网展示地址。
func lanIP() string {
	ifas, err := net.Interfaces()
	if err == nil {
		for _, ifa := range ifas {
			if ifa.Flags&net.FlagUp == 0 || ifa.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := ifa.Addrs()
			for _, a := range addrs {
				if ipn, ok := a.(*net.IPNet); ok {
					if ip4 := ipn.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
						return ip4.String()
					}
				}
			}
		}
	}
	return "127.0.0.1"
}

func (s *Server) handleQR(w http.ResponseWriter, _ *http.Request) {
	target := "http://" + s.host + ":" + s.port
	size := 256
	png, err := qrcode.Encode(target, qrcode.Medium, size)
	if err != nil {
		http.Error(w, "二维码生成失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func main() {
	port := flag.String("port", "8080", "监听端口")
	dir := flag.String("dir", "./data", "数据目录（接收的文件存放位置）")
	limit := flag.Int64("limit", 0, "全局限速 KB/s，0 表示不限速")
	flag.Parse()

	store, err := NewStore(*dir)
	if err != nil {
		log.Fatalf("初始化数据目录失败: %v", err)
	}

	host := lanIP()
	limiter := NewLimiter(*limit * 1024)
	srv := &Server{
		store:   store,
		limiter: limiter,
		host:    host,
		port:    *port,
		limitKB: *limit,
	}

	sub, _ := fs.Sub(staticFS, "static")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.HandleFunc("GET /api/info", srv.handleInfo)
	mux.HandleFunc("GET /api/files", srv.handleFiles)
	mux.HandleFunc("POST /api/upload/start", srv.handleStart)
	mux.HandleFunc("POST /api/upload/chunk/{sid}/{idx}", srv.handleChunk)
	mux.HandleFunc("GET /api/download", srv.handleDownload)
	mux.HandleFunc("DELETE /api/files", srv.handleDelete)
	mux.HandleFunc("POST /api/settings", srv.handleSettings)
	mux.HandleFunc("GET /api/qr", srv.handleQR)

	addr := ":" + *port
	fmt.Println()
	log.Printf("LanShare 已启动")
	log.Printf("  本机访问：   http://localhost:%s", *port)
	log.Printf("  局域网访问： http://%s:%s", host, *port)
	log.Printf("  扫码连接：   浏览器打开 /api/qr 或首页点击「扫码连接」")
	log.Printf("  数据仅保存在本机目录 %s，不经过公网与第三方服务器", *dir)
	fmt.Println()

	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
	os.Exit(0)
}
