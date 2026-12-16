package main

import (
	"context"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func secret(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 128 {
		return nil, errors.New("missing secret file " + filepath.Base(path))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != 32 {
		return nil, errors.New("expected 64 hex characters in " + filepath.Base(path))
	}
	return key, nil
}

func configured(dir, path string) (*service, error) {
	key, err := secret(filepath.Join(dir, "encryption.key"))
	if err != nil {
		return nil, err
	}
	admin, err := secret(filepath.Join(dir, "admin.token"))
	if err != nil {
		return nil, err
	}
	if string(key) == string(admin) {
		return nil, errors.New("admin and encryption secrets must differ")
	}
	file := filepath.Join(dir, "huawei_push.json")
	verify, err := newHuawei(file, os.Getenv("FRESH_VERIFY_CATEGORY"))
	if err != nil {
		return nil, err
	}
	reminder, err := newHuawei(file, os.Getenv("FRESH_REMINDER_CATEGORY"))
	if err != nil {
		return nil, err
	}
	s, err := openStore(path, key)
	if err != nil {
		return nil, err
	}
	s.verification, s.reminder = verify, reminder
	s.adminDigest = s.hash("admin", hex.EncodeToString(admin))
	s.approved = os.Getenv("FRESH_APPROVED") == "true"
	return s, nil
}
func (s *service) serve(ctx context.Context) error {
	if err := s.cleanup(); err != nil {
		return err
	}
	var servers []*http.Server
	fatal := make(chan error, 2)
	for addr, handler := range map[string]http.Handler{":8080": s.public(), ":8081": s.admin()} {
		srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 16 << 10}
		servers = append(servers, srv)
		go func() { fatal <- srv.ListenAndServe() }()
	}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 110*time.Second)
		defer cancel()
		for _, srv := range servers {
			srv.Shutdown(stop)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fatal:
			return err
		case <-tick.C:
			if err := s.cleanup(); err != nil {
				log.Print("database cleanup failed")
			}
		}
	}
}
func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		client := http.Client{Timeout: 3 * time.Second}
		res, err := client.Get("http://127.0.0.1:8080/healthz")
		if err != nil || res.StatusCode != 200 {
			os.Exit(1)
		}
		res.Body.Close()
		return
	}
	syscall.Umask(0077)
	s, err := configured("/run/secrets", "/data/freshpush.db")
	if err != nil {
		log.Fatal(err)
	}
	defer s.db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("Fresh Push starting, approved=%t", s.approved)
	if err = s.serve(ctx); err != nil {
		log.Fatal(err)
	}
}
