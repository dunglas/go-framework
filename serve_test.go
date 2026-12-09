package laravel

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/routing"
)

func TestServeRefusesAKeyThatIsntValid(t *testing.T) {
	app := application(t, t.TempDir(), func(cfg *config.Config) { cfg.App.Key = "base64:dG9vIHNob3J0" })

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var out bytes.Buffer
	err := app.serve(ctx, "127.0.0.1:0", console.New(nil, &out, &out))

	if err == nil || !strings.Contains(err.Error(), "is 9 bytes, but AES-256-CBC needs 32") {
		t.Errorf("serve returned %v, want the key's problem", err)
	}
	if strings.Contains(out.String(), "Server running") {
		t.Errorf("serve started with a key that isn't valid:\n%s", out.String())
	}
}

func TestServeHoldsConnectionsPastMaxConnections(t *testing.T) {
	app := application(t, t.TempDir(), func(cfg *config.Config) {
		cfg.Server.MaxConnections = 1
		cfg.Server.ShutdownTimeout = time.Second
	})
	ctx, cancel := context.WithCancel(t.Context())
	output, written := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- app.serve(ctx, "127.0.0.1:0", console.New(nil, written, written)) }()
	defer func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serve returned %v", err)
		}
	}()

	banner, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, output)
	_, rest, _ := strings.Cut(banner, "http://")
	addr, _, _ := strings.Cut(rest, "`")

	get := func(conn net.Conn, wait time.Duration) (string, error) {
		if _, err := io.WriteString(conn, "GET /up HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
			return "", err
		}
		conn.SetReadDeadline(time.Now().Add(wait))

		return bufio.NewReader(conn).ReadString('\n')
	}
	first, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if status, err := get(first, 5*time.Second); !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Fatalf("the first connection got %q, %v", status, err)
	}
	second, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	if status, err := get(second, 100*time.Millisecond); err == nil {
		t.Errorf("a second connection was answered with %q while the first was open", status)
	}
	first.Close()
	second.SetReadDeadline(time.Now().Add(5 * time.Second))
	if status, err := bufio.NewReader(second).ReadString('\n'); !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Errorf("once the first connection closed, the second got %q, %v", status, err)
	}
}

func TestShutdownEndsAStreamingHandler(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.Server.ShutdownTimeout = time.Minute
	ended := make(chan error, 1)
	app, err := New(Options{Config: cfg, Routes: Routes{
		Bare: func(route *routing.Router, _ *config.Config) {
			route.HandleStream("GET /stream", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "open\n")
				http.NewResponseController(w).Flush()
				<-r.Context().Done()
				ended <- r.Context().Err()
			}))
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	output, written := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- app.serve(ctx, "127.0.0.1:0", console.New(nil, written, written)) }()
	banner, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, output)
	_, rest, _ := strings.Cut(banner, "http://")
	addr, _, _ := strings.Cut(rest, "`")

	res, err := http.Get("http://" + addr + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); line != "open\n" {
		t.Fatalf("the stream started with %q, %v", line, err)
	}

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the open stream held the shutdown up")
	}
	if err := <-ended; err == nil {
		t.Error("the handler's request wasn't canceled")
	}
}
