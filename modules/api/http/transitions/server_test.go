package transitions

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/cors"
)

func TestListen_BusyPortFailsSynchronously(t *testing.T) {
	busy, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := strings.TrimPrefix(busy.Addr().String(), "[::]:")

	r := newTestHTTP().Listen(port)
	if r.Success || r.Error == nil || !strings.Contains(r.Error.Error(), "failed to listen") {
		t.Fatalf("Listen on a busy port = %+v, want a synchronous failure", r)
	}
}

func TestListenThenServe_ServesAndStopsOnContextCancel(t *testing.T) {
	sharedCORS.Store(cors.New(cors.Options{}))
	registerPing.Do(func() {
		http.DefaultServeMux.HandleFunc("/listen-serve-test", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "pong")
		})
	})

	h := newTestHTTP()
	lr := h.Listen("0")
	if !lr.Success {
		t.Fatalf("Listen: %+v", lr)
	}
	addr := lr.Response.(string)

	handler, err := h.buildHandler()
	if err != nil {
		t.Fatal(err)
	}
	listenersMu.Lock()
	ln := listeners[addr]
	delete(listeners, addr)
	listenersMu.Unlock()
	if ln == nil {
		t.Fatal("Listen did not register its listener")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveListener(ctx, newHTTPServer(addr, handler), ln) }()

	port := addr[strings.LastIndex(addr, ":")+1:]
	var body string
	for i := 0; i < 50; i++ {
		resp, err := http.Get("http://127.0.0.1:" + port + "/listen-serve-test")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body = string(b)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if body != "pong" {
		t.Fatalf("served body = %q, want pong", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("graceful stop returned %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop when its context was cancelled")
	}
}

func TestServe_UnknownListener(t *testing.T) {
	r := newTestHTTP().Serve(":nope")
	if r.Success || r.Error == nil || !strings.Contains(r.Error.Error(), "run Listen first") {
		t.Fatalf("Serve on unknown listener = %+v", r)
	}
}

func TestBuildHandler_RequiresCORS(t *testing.T) {
	sharedCORS.Store(nil)
	if _, err := newTestHTTP().buildHandler(); err == nil || !strings.Contains(err.Error(), "SetupCORS") {
		t.Fatalf("buildHandler without CORS = %v", err)
	}
}

var registerPing sync.Once // the default mux rejects a pattern registered twice

func newTestHTTP() *httpTransitions { return NewHTTPTransitions().(*httpTransitions) }

// A not-found workflow set on one instance must be seen by another: a container
// runs every bean on its own engine, hence its own httpTransitions.
func TestNotFoundWorkflowIsSharedAcrossInstances(t *testing.T) {
	sharedNotFound.Store(nil)
	t.Cleanup(func() { sharedNotFound.Store(nil) })

	a, b := &httpTransitions{}, &httpTransitions{}
	if got := b.notFound(); got != "" {
		t.Fatalf("notFound before set = %q", got)
	}
	if r := a.SetNotFoundWorkflow("handlers/nf.wsl"); !r.Success {
		t.Fatal("SetNotFoundWorkflow failed")
	}
	if got := b.notFound(); got != "handlers/nf.wsl" {
		t.Errorf("other instance sees %q, want handlers/nf.wsl", got)
	}
}
