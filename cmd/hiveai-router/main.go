// Command hiveai-router is the inference gateway of the Hive
// product line: an OpenAI-compatible, zero-dependency Go binary that
// routes client keys to pooled provider accounts with bounded
// fallback, and bills every completed request.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/weir-social/hiveai-router/internal/config"
	"github.com/weir-social/hiveai-router/internal/httpapi"
	"github.com/weir-social/hiveai-router/internal/ledger"
	"github.com/weir-social/hiveai-router/internal/router"
)

func main() {
	var (
		showVersion bool
		port        int
	)
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.IntVar(&port, "port", 0, "override the listen port (default 20129)")
	flag.Parse()

	if showVersion {
		fmt.Println("HiveAI Router 0.1.0 (go binary, zero dependencies)")
		return
	}
	if port != 0 {
		os.Setenv(config.EnvPort, fmt.Sprintf("%d", port))
	}

	cfg, err := config.Load()
	if err != nil {
		fatalf("%v", err)
	}

	home, _ := config.Home()
	led, err := ledger.New(filepath.Join(home, "data"))
	if err != nil {
		fatalf("ledger: %v", err)
	}

	mgr, err := config.NewManager(mustConfigPath())
	if err != nil {
		fatalf("%v", err)
	}
	rt := router.New(mgr)
	api := &httpapi.Server{Cfg: mgr, Rt: rt, Led: led}

	bind := cfg.Server.Bind
	addr := net.JoinHostPort(loopHost(bind), fmt.Sprint(cfg.Server.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fatalf("listen on %s: %v", addr, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: api.Handler()}
	go srv.Serve(ln)

	printBanner(cfg, addr, len(cfg.Keys), len(cfg.Providers))

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	fmt.Println("hiveai-router: shut down.")
}

func printBanner(cfg *config.Config, addr string, keys, providers int) {
	sep := "──────────────────────────────────────────────"
	fmt.Println(sep)
	fmt.Println("  HiveAI Router 0.1.0 — the Hive gateway")
	fmt.Println(sep)
	fmt.Printf("  API (OpenAI-compatible): http://%s/v1\n", addr)
	fmt.Printf("  Providers: %d   Client keys: %d\n", providers, keys)
	if v := os.Getenv(config.EnvToken); v == "" {
		fmt.Println("  Usage API: disabled (set HIVEAI_TOKEN to enable GET /v1/usage)")
	} else {
		fmt.Println("  Usage API: GET /v1/usage with the HIVEAI_TOKEN as bearer")
	}
	fmt.Printf("  Config: %s\n", mustConfigPath())
	fmt.Println()
	fmt.Println("  Point Hive at it: base URL http://127.0.0.1:20129/v1 with any client key.")
	fmt.Println("  Keep this terminal open. Press Ctrl+C to stop.")
	fmt.Println(sep)
}

func mustConfigPath() string {
	p, err := config.Path()
	if err != nil {
		fatalf("%v", err)
	}
	return p
}

func loopHost(bind string) string {
	if bind == "" || bind == "localhost" {
		return "127.0.0.1"
	}
	return bind
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "hiveai-router: "+format+"\n", args...)
	os.Exit(1)
}
