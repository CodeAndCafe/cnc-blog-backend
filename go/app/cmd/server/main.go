// Command server runs the standalone pure-Go cnc-blog-backend HTTP server,
// ported from rust/app/src/main.rs.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/router"
)

const (
	appName                       = "cnc-blog-backend"
	appVersion                    = "0.1.0"
	defaultPort            uint16 = 3001
	shutdownGrace                 = 15 * time.Second
	tcpKeepAlive                  = 30 * time.Second
	maxHeaderBytes                = 1 << 20 // 1 MiB explicit header cap
	healthcheckHTTPTimeout        = 4 * time.Second
)

func parseBindAddr(lookup func(string) (string, bool)) string {
	port := defaultPort
	if rawPort, ok := lookup("PORT"); ok && rawPort != "" {
		if parsed, err := strconv.ParseUint(rawPort, 10, 16); err == nil {
			port = uint16(parsed)
		}
	}

	hostRaw := "0.0.0.0"
	if rawHost, ok := lookup("HOST_NAME"); ok && rawHost != "" {
		hostRaw = rawHost
	}

	var ip net.IP
	if strings.EqualFold(hostRaw, "localhost") {
		ip = net.IPv4(127, 0, 0, 1)
	} else if parsed := net.ParseIP(hostRaw); parsed != nil {
		ip = parsed
	} else {
		ip = net.IPv4zero
	}

	return net.JoinHostPort(ip.String(), strconv.Itoa(int(port)))
}

type tcpNoDelayListener struct {
	*net.TCPListener
}

func (l tcpNoDelayListener) Accept() (net.Conn, error) {
	tc, err := l.AcceptTCP()
	if err != nil {
		return nil, err
	}
	_ = tc.SetNoDelay(true)
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(tcpKeepAlive)
	return tc, nil
}

func hasVersionFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--version" || arg == "-V" {
			return true
		}
	}
	return false
}

func hasHealthcheckFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--healthcheck" {
			return true
		}
	}
	return false
}

func resolveHealthcheckURL(lookup func(string) (string, bool)) string {
	port := defaultPort
	if rawPort, ok := lookup("PORT"); ok && rawPort != "" {
		if parsed, err := strconv.ParseUint(strings.TrimSpace(rawPort), 10, 16); err == nil && parsed > 0 {
			port = uint16(parsed)
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d/health", port)
}

func runHealthcheck(targetURL string) int {
	client := &http.Client{Timeout: healthcheckHTTPTimeout}
	resp, err := client.Get(targetURL)
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return 0
	}
	return 1
}

func run(args []string) int {
	if hasVersionFlag(args) {
		fmt.Printf("%s %s\n", appName, appVersion)
		return 0
	}
	if hasHealthcheckFlag(args) {
		return runHealthcheck(resolveHealthcheckURL(os.LookupEnv))
	}

	router.InitLogging()

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	app, st, rt, err := router.InitExpressApp(rootCtx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Startup failed: %v\n", err)
		return 1
	}
	defer st.Close()

	addr := parseBindAddr(os.LookupEnv)
	rawListener, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to bind %s: %v\n", addr, err)
		return 1
	}

	var listener net.Listener = rawListener
	if tcpLn, ok := rawListener.(*net.TCPListener); ok {
		listener = tcpNoDelayListener{TCPListener: tcpLn}
	}

	srv := &http.Server{
		Handler:           app,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-sigCh:
		case <-rootCtx.Done():
			return
		}
		if rt != nil {
			rt.TriggerShutdown()
		}
		cancelRoot()
		shutCtx, cancelShut := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancelShut()
		_ = srv.Shutdown(shutCtx)
	}()

	serveErr := srv.Serve(listener)
	cancelRoot()
	<-shutdownDone

	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", serveErr)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:]))
}
