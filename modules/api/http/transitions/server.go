package transitions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kuetix/std-http/httplog"
	"github.com/rs/cors"
)

// The server is split into two small steps so it can be composed in a
// container (see the engine's `container` workflows) instead of being one
// blocking transition:
//
//	bean Listener { action api/http/http.Listen(port: $args.port ?? "9999") }
//	bean Server go needs Routes { action api/http/http.Serve(listener: $bean.Listener) }
//
// Listen binds the socket and returns, so a busy port fails the boot instead
// of surfacing later in a background goroutine. Serve is the blocking half and
// runs detached (`go`); it stops, draining in-flight requests, when the
// engine's application context is cancelled or on SIGINT/SIGTERM.
// StartServer remains the one-step form for plain workflows.

var (
	listenersMu sync.Mutex
	listeners   = map[string]net.Listener{}

	// sharedCORS is the CORS handler of the most recent SetupCORS. A workflow
	// shares it through its context; a container runs SetupCORS in a different
	// bean context, so Serve falls back to this.
	sharedCORS atomic.Pointer[cors.Cors]
)

// buildHandler composes CORS, request logging and the optional
// ServerHandlerWrapper around the default mux, in that order.
func (h *httpTransitions) buildHandler() (http.Handler, error) {
	var c *cors.Cors
	if h.GetSession() != nil {
		c, _ = h.GetValue("CORS").(*cors.Cors)
	}
	if c == nil {
		c = sharedCORS.Load()
	}
	if c == nil {
		return nil, errors.New("CORS is not configured: run SetupCORS before starting the server")
	}
	var handler http.Handler = c.Handler(http.DefaultServeMux)
	handler = httplog.Middleware(handler) // no-op passthrough when disabled
	if ServerHandlerWrapper != nil {
		handler = ServerHandlerWrapper(handler)
	}
	return handler, nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: envDuration("HTTP_READ_HEADER_TIMEOUT", 10*time.Second),
		ReadTimeout:       envDuration("HTTP_READ_TIMEOUT", 30*time.Second),
		WriteTimeout:      envDuration("HTTP_WRITE_TIMEOUT", 60*time.Second),
		IdleTimeout:       envDuration("HTTP_IDLE_TIMEOUT", 120*time.Second),
		MaxHeaderBytes:    envInt("HTTP_MAX_HEADER_BYTES", 1<<20),
	}
}

// listenAndServe binds srv.Addr and serves it (see serveListener).
func listenAndServe(ctx context.Context, srv *http.Server) error {
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	return serveListener(ctx, srv, ln)
}

// serveListener serves srv on ln until ctx is done or SIGINT/SIGTERM arrives,
// then drains in-flight requests. A graceful stop returns nil.
func serveListener(ctx context.Context, srv *http.Server, ln net.Listener) error {
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-sigCtx.Done()
		fmt.Println("\nShutting down HTTP server (draining in-flight requests)...")
		sctx, cancel := context.WithTimeout(context.Background(), envDuration("HTTP_SHUTDOWN_TIMEOUT", 20*time.Second))
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil {
			fmt.Printf("HTTP server shutdown error: %v\n", err)
		}
		httplog.Close()
	}()

	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}
	stop() // let the shutdown goroutine finish if Serve failed on its own
	<-shutdownDone
	return err
}

// sharedNotFound mirrors httpTransitions.notFoundWorkflow across instances, like
// sharedCORS: workflows that run each step on its own engine (containers) get a
// separate service-transition instance per step.
var sharedNotFound atomic.Pointer[string]

// notFound is the not-found workflow set by SetNotFoundWorkflow on any instance.
func (h *httpTransitions) notFound() string {
	if h.notFoundWorkflow != "" {
		return h.notFoundWorkflow
	}
	if p := sharedNotFound.Load(); p != nil {
		return *p
	}
	return ""
}
