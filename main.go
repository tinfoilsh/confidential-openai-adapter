package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	tinfoil "github.com/tinfoilsh/tinfoil-go"
)

func main() {
	addr := flag.String("addr", cmp.Or(os.Getenv("TINFOIL_ADDR"), ":8443"), "listen address")
	gateway := flag.String("gateway", cmp.Or(os.Getenv("TINFOIL_GATEWAY_URL"), "https://inference-gateway.tinfoil.sh"), "tinfoil-gateway base URL")
	certFile := flag.String("cert", os.Getenv("TINFOIL_TLS_CERT"), "TLS certificate; without one the listener is plaintext, for a CVM whose shim already terminates TLS")
	keyFile := flag.String("key", os.Getenv("TINFOIL_TLS_KEY"), "TLS private key")
	flag.Parse()

	base, err := url.Parse(strings.TrimRight(*gateway, "/"))
	if err != nil || base.Host == "" {
		slog.Error("gateway must be an absolute URL", "gateway", *gateway, "error", err)
		os.Exit(1)
	}

	// Cache namespaces and replica routing reset on restart.
	root := make([]byte, 32)
	rand.Read(root)

	gw, err := newGateway(base, root)
	if err != nil {
		slog.Error("configure gateway", "gateway", base, "error", err)
		os.Exit(1)
	}

	// Leave WriteTimeout unset for long-running streamed completions.
	srv := &http.Server{Addr: *addr, Handler: newAdapter(gw.Transport, base, root), ReadHeaderTimeout: 10 * time.Second}
	signalled, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(signalled, func() { srv.Shutdown(context.Background()) })

	slog.Info("listening", "addr", *addr, "gateway", base, "tls", *certFile != "")
	if *certFile != "" {
		err = srv.ListenAndServeTLS(*certFile, *keyFile)
	} else {
		err = srv.ListenAndServe()
	}
	if err != http.ErrServerClosed {
		slog.Error("serve", "error", err)
		os.Exit(1)
	}
}

// newGateway serves the models the gateway offers from Tinfoil's inference
// config registry projects, each verified against its project.
func newGateway(base *url.URL, root []byte) (*tinfoil.GatewayHTTPClient, error) {
	return tinfoil.NewGatewayHTTPClient(&tinfoil.GatewayOptions{
		URL:             base.String(),
		UserCacheSecret: hex.EncodeToString(root),
	})
}
