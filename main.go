package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultWorkspace = ".tela-orcehstrator"

type service struct {
	directVideoArtifact bool
	telaKey             string
	root                string
	key                 [32]byte
	telaURL             string
	tela                *http.Client
	download            *http.Client
	callback            *http.Client
	ctx                 context.Context
	mu                  sync.Mutex
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	telaPort := flag.Int("tela-port", 8765, "local Tela server port")
	flag.Parse()

	key := os.Getenv("TELA_ORCHESTRATOR_KEY")
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, " \t\r\n") {
		return errors.New("set TELA_ORCHESTRATOR_KEY to a nonempty Bearer token")
	}
	if *telaPort < 1 || *telaPort > 65535 {
		return errors.New("invalid Tela port")
	}
	workspace := os.Getenv("TELA_ORCHESTRATOR_WORKSPACE")
	if workspace == "" {
		workspace = defaultWorkspace
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	baseURL := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(*telaPort))
	s, err := newService(ctx, workspace, key, baseURL)
	if err != nil {
		return err
	}
	s.directVideoArtifact = os.Getenv("TELA_ORCHESTRATOR_DIRECT_VIDEO_ARTIFACT") == "1"
	if s.directVideoArtifact {
		s.telaKey = key
	}
	lock, err := os.OpenFile(filepath.Join(s.root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := tryLockWorkspace(lock); err != nil {
		return fmt.Errorf("lock workspace: %w", err)
	}

	if err := s.resume(); err != nil {
		return err
	}
	server := &http.Server{
		Addr: *listen, Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Minute, IdleTimeout: time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			server.Close()
		}
	}()
	log.Printf("listening on %s with Tela at %s and workspace %s", *listen, baseURL, s.root)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	return nil
}

func newService(ctx context.Context, root, key, telaURL string) (*service, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{"files", "jobs"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			return nil, err
		}
	}
	return &service{
		root: root, key: sha256.Sum256([]byte("Bearer " + key)), ctx: ctx, telaURL: telaURL,
		tela:     &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Minute, CheckRedirect: noRedirect},
		download: publicClient(2*time.Minute, true),
		callback: publicClient(10*time.Second, false),
	}, nil
}

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	native, _ := url.Parse(s.telaURL)
	proxy := httputil.NewSingleHostReverseProxy(native)
	proxy.Transport = s.tela.Transport
	direct := func(w http.ResponseWriter, r *http.Request) {
		if !s.directVideoArtifact {
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}
	mux.HandleFunc("POST /v1/videos", direct)
	mux.HandleFunc("GET /v1/videos/{id}/content", direct)
	mux.HandleFunc("POST /files", s.upload)
	mux.HandleFunc("DELETE /files/{id}", s.deleteFile)
	mux.HandleFunc("POST /jobs", s.createJob)
	mux.HandleFunc("POST /jobs/watch", s.registerVideoWatch)
	mux.HandleFunc("GET /internal/native-auth", func(w http.ResponseWriter, _ *http.Request) {
		if !s.directVideoArtifact {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /jobs/{id}", s.getJob)
	mux.HandleFunc("GET /jobs/{id}/artifact", s.getArtifact)
	mux.HandleFunc("DELETE /jobs/{id}", s.deleteJob)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			s.health(w, r)
			return
		}
		token := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(token[:], s.key[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, "Bearer token required")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *service) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	resp, err := s.telaHTTP(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		fail(w, http.StatusBadGateway, "Tela health check failed")
		return
	}
	defer resp.Body.Close()
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

func respond(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}
