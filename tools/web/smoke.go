package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/net/html"
)

// smoke boots a built binary on a fresh database on $OPENRAILS_SMOKE_DSN and
// the Redis at $OPENRAILS_SMOKE_REDIS_ADDR, reads its embedded checkout page
// and the page's own scripts, and writes their digests to the report. It
// creates no merchant, customer, PSP or payment and reads nothing from a
// source dist. Only the CI-native target runs: the others embed the same
// assets.
func smoke(args []string) error {
	flags := flag.NewFlagSet("smoke", flag.ExitOnError)
	binary := flags.String("binary", "", "the built openrails binary")
	report := flags.String("report", "", "the JSON report to write")
	target := flags.String("target", "linux_amd64", "the binary's GOOS_GOARCH")
	_ = flags.Parse(args)
	if *binary == "" || *report == "" {
		return errors.New(usage)
	}
	if !strings.HasPrefix(*target, "linux_amd64") {
		return nil
	}
	dsn, redis := os.Getenv("OPENRAILS_SMOKE_DSN"), os.Getenv("OPENRAILS_SMOKE_REDIS_ADDR")
	if dsn == "" || redis == "" {
		return errors.New("smoke needs OPENRAILS_SMOKE_DSN and OPENRAILS_SMOKE_REDIS_ADDR")
	}
	bin, err := filepath.Abs(*binary)
	if err != nil {
		return err
	}
	reportPath, err := filepath.Abs(*report)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		return err
	}
	ctx := context.Background()
	owned, drop, err := ownedDatabase(ctx, dsn)
	if err != nil {
		return err
	}
	defer drop()
	tmp, err := os.MkdirTemp("", "openrails-native-assets-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	apiPort, checkoutPort := freePort(), freePort()
	for checkoutPort == apiPort {
		checkoutPort = freePort()
	}
	origin, checkout := "http://127.0.0.1:"+strconv.Itoa(apiPort), "127.0.0.1:"+strconv.Itoa(checkoutPort)
	config, _ := json.Marshal(map[string]any{
		"port":     apiPort,
		"database": map[string]string{"url": owned}, "redis": map[string]string{"url": "redis://" + redis},
		"public_url": origin, "checkout_origin": "http://" + checkout,
	})
	configPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		return err
	}
	logPath := strings.TrimSuffix(reportPath, filepath.Ext(reportPath)) + ".server.log"
	log, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer log.Close()
	child := exec.Command(bin, "--config", configPath, "run-server")
	child.Dir, child.Stdout, child.Stderr = tmp, log, log
	// No other application's database, auth or provider settings; AuthKit
	// writes the loopback issuer's development keys under XDG_STATE_HOME.
	child.Env = []string{"XDG_STATE_HOME=" + filepath.Join(tmp, "state")}
	for _, key := range []string{"PATH", "HOME", "LANG", "TZ"} {
		if v, ok := os.LookupEnv(key); ok {
			child.Env = append(child.Env, key+"="+v)
		}
	}
	if err := child.Start(); err != nil {
		return err
	}
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	defer func() {
		_ = child.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = child.Process.Kill()
			<-exited
		}
	}()

	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		select {
		case <-exited:
			return fmt.Errorf("native server exited; see %s", logPath)
		default:
		}
		if _, _, err := get(origin, "/health/ready", ""); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("native server readiness timed out; see %s", logPath)
		}
	}
	contentType, page, err := get(origin, "/pay/in_00000000-0000-4000-8000-000000000001", checkout)
	if err != nil {
		return err
	}
	if contentType != "text/html" {
		return errors.New("checkout returned no HTML")
	}
	root, sources := pageAssets(page)
	if !root {
		return errors.New("checkout application root is absent")
	}
	type script struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
		Bytes  int    `json:"bytes"`
	}
	var scripts []script
	for _, src := range sources {
		u, err := url.Parse(src)
		if err != nil {
			return err
		}
		if u.Host != "" && u.Host != checkout {
			continue // a vendor's script is not this artifact's
		}
		if !strings.HasPrefix(u.Path, "/assets/") {
			return fmt.Errorf("unexpected embedded checkout script path %s", u.Path)
		}
		contentType, body, err := get(origin, u.RequestURI(), checkout)
		if err != nil {
			return err
		}
		if !strings.Contains(contentType, "javascript") || len(body) <= 100 {
			return fmt.Errorf("checkout script %s was not served", u.Path)
		}
		scripts = append(scripts, script{u.Path, digest(body), len(body)})
	}
	if scripts == nil {
		return errors.New("checkout HTML references no embedded JavaScript")
	}
	built, err := os.ReadFile(bin)
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(map[string]any{"binary_sha256": digest(built), "checkout_html_sha256": digest(page), "scripts": scripts}, "", "  ")
	if err := os.WriteFile(reportPath, append(out, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("Native checkout HTML and %d embedded JavaScript asset(s) passed\n", len(scripts))
	return nil
}

// ownedDatabase creates a database of its own on dsn's server and returns its
// URL and how to drop it.
func ownedDatabase(ctx context.Context, dsn string) (string, func(), error) {
	var suffix [16]byte
	_, _ = rand.Read(suffix[:])
	name := pgx.Identifier{"openrails_native_assets_" + hex.EncodeToString(suffix[:])}.Sanitize()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", nil, err
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		admin.Close(ctx)
		return "", nil, err
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", nil, err
	}
	u.Path = "/" + strings.Trim(name, `"`)
	return u.String(), func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	}, nil
}

// get fetches path from origin, as host when it is not empty.
func get(origin, path, host string) (string, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, origin+path, nil)
	if err != nil {
		return "", nil, err
	}
	if host != "" {
		req.Host = host
	}
	res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return "", nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return "", nil, err
	}
	if res.StatusCode >= 400 {
		return "", nil, fmt.Errorf("GET %s: %s", path, res.Status)
	}
	mediaType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	return mediaType, body, nil
}

// pageAssets reports whether a page has the application's root and lists its
// script sources.
func pageAssets(page []byte) (root bool, sources []string) {
	z := html.NewTokenizer(strings.NewReader(string(page)))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return root, sources
		case html.StartTagToken, html.SelfClosingTagToken:
			t := z.Token()
			attrs := map[string]string{}
			for _, a := range t.Attr {
				attrs[a.Key] = a.Val
			}
			root = root || t.Data == "div" && attrs["id"] == "root"
			if t.Data == "script" && attrs["src"] != "" {
				sources = append(sources, attrs["src"])
			}
		}
	}
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
