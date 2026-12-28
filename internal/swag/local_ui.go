package swag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/Andy-swag/swag/web"
)

// defaultLocalUI is where a node serves the hub's web UI on its own computer.
const defaultLocalUI = "127.0.0.1:17788"

// nodeUI is this node's local UI address, told to the hub when connecting.
var nodeUI string

// startLocalUI makes the hub's web UI available at http://127.0.0.1:<port> on
// this computer, and returns that address ("" if it isn't serving). Browsers
// treat 127.0.0.1 as a secure origin, so Chrome offers "Install Swag" (a
// Dock app) and notifications work, which they don't on the hub's plain-HTTP
// LAN address. Each browser still signs in on its own; this only forwards.
func startLocalUI(ctx context.Context, addr, hub string) string {
	if addr == "" || addr == "off" {
		return ""
	}
	target, err := url.Parse(hub)
	if err != nil || target.Host == "" {
		log.Printf("本机界面：hub 地址不对（%q）", hub)
		return ""
	}
	proxy := &httputil.ReverseProxy{
		Transport: &http.Transport{
			Proxy:                 nil, // reach the hub directly on LAN/VPN, never through local HTTP_PROXY
			MaxIdleConns:          32,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Header.Del("X-Forwarded-For")
		},
		FlushInterval: -1, // event streams (SSE) pass through as they come
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("连不上 hub（" + hub + "）：" + err.Error() + "\n"))
		},
	}
	handler := localUIHandler(web.FS, proxy)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("本机界面没有启动（%s）：%v", addr, err)
		return ""
	}
	port := ln.Addr().(*net.TCPAddr).Port
	local := fmt.Sprintf("http://127.0.0.1:%d", port)
	log.Printf("本机界面：%s （静态资源本地直出，API 转发到 %s）", local, hub)
	hs := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		hs.Shutdown(sc)
	}()
	go func() {
		if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("本机界面停止：%v", err)
		}
	}()
	return local
}

// localUIHandler serves embedded static web assets locally in 0ms so the UI
// stays snappy even over slow/high-latency VPN links, while forwarding API,
// auth-query (?t= / ?pair=), and SSE requests to the remote hub.
func localUIHandler(staticFS fs.FS, proxy http.Handler) http.Handler {
	fileServer := http.FileServer(http.FS(staticFS))
	var etags sync.Map
	etagFor := func(p string) string {
		if v, ok := etags.Load(p); ok {
			return v.(string)
		}
		b, err := fs.ReadFile(staticFS, p)
		if err != nil {
			return ""
		}
		sum := sha256.Sum256(b)
		tag := `"` + hex.EncodeToString(sum[:8]) + `"`
		etags.Store(p, tag)
		return tag
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			r.URL.Query().Get("t") == "" && r.URL.Query().Get("pair") == "" &&
			!strings.HasPrefix(r.URL.Path, "/api/") &&
			!strings.HasPrefix(r.URL.Path, "/ws") {
			clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
			if clean == "" {
				clean = "index.html"
			}
			if f, err := staticFS.Open(clean); err == nil {
				fi, statErr := f.Stat()
				f.Close()
				if statErr == nil && !fi.IsDir() {
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("X-Content-Type-Options", "nosniff")
					if tag := etagFor(clean); tag != "" {
						w.Header().Set("ETag", tag)
						if r.Header.Get("If-None-Match") == tag {
							w.WriteHeader(http.StatusNotModified)
							return
						}
					}
					fileServer.ServeHTTP(w, r)
					return
				}
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

// localApp: if the browser asking runs on a computer with a local UI (a node
// that connects from the same address, or the hub's own machine), where it is.
// A page on the LAN address can't look at 127.0.0.1 itself.
func (s *Server) localApp(w http.ResponseWriter, r *http.Request) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip == "" || net.ParseIP(ip).IsLoopback() {
		writeJSON(w, 200, map[string]any{})
		return
	}
	ms := s.herdr.Machines()
	for _, m := range ms {
		if !m.Local && m.Online && m.ui != "" && m.ip == ip {
			writeJSON(w, 200, map[string]any{"url": m.ui, "machine": m.Name})
			return
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil && s.port != 0 {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.String() == ip {
				writeJSON(w, 200, map[string]any{"url": fmt.Sprintf("http://127.0.0.1:%d", s.port), "machine": ms[0].Name})
				return
			}
		}
	}
	writeJSON(w, 200, map[string]any{})
}
