package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
)

const chartDir = "deploy/helm/openrails"

var (
	chartVersion = regexp.MustCompile(`^v\d+\.\d+\.\d+(-0\.(\d{14})-([0-9a-f]{12}))?$`)
	serviceDoc   = regexp.MustCompile(`(?m)^kind: Service$`)
	metricsPort  = regexp.MustCompile(`(?m)^\s*- name: metrics$`)
	clusterIP    = regexp.MustCompile(`(?m)^  type: ClusterIP$`)
	imageLine    = regexp.MustCompile(`(?m)^[ \t]+image:[ \t]*(.*)$`)
)

// chart audits the chart as a release renders it: at the server module's
// pinned root version (a pseudo-version must be that exact public commit),
// never unpinned, its unauthenticated metrics port only on a ClusterIP
// Service, its images only from OpenRails' publishers, then Trivy over the
// chart and the render.
func chart() error {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return err
	}
	if err := os.Chdir(strings.TrimSpace(string(top))); err != nil {
		return err
	}
	version, err := rootVersion()
	if err != nil {
		return err
	}
	m := chartVersion.FindStringSubmatch(version)
	if m == nil {
		return fmt.Errorf("the server module pins the root at %s, not a concrete version", version)
	}
	if m[1] != "" {
		if err := publicCommit(version, m[2], m[3]); err != nil {
			return err
		}
		fmt.Println("Auditing source candidate chart context; this does not verify a published image or release.")
	}
	dir, err := os.MkdirTemp("", "openrails-chart-security-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	render := func(extra ...string) ([]byte, error) {
		args := append([]string{"template", "openrails", chartDir, "--namespace", "openrails", "--kube-version", "1.30.0"}, extra...)
		return exec.Command("helm", args...).Output()
	}
	// A source checkout's appVersion is latest: rendering without a tag must fail.
	if _, err := render(); err == nil {
		return errors.New("the chart rendered an unpinned latest image")
	}
	released, err := render("--set-string", "image.tag="+version)
	if err != nil {
		return fmt.Errorf("helm template: %w", err)
	}
	// /metrics has no auth: only a ClusterIP Service may carry it, whatever
	// service.type is.
	exposed, err := render("--set-string", "image.tag="+version, "--set", "service.type=LoadBalancer")
	if err != nil {
		return fmt.Errorf("helm template: %w", err)
	}
	if err := metricsOnClusterIP(string(exposed)); err != nil {
		return err
	}
	data := "tools/ci/trivy"
	if err := trustedImages(string(released), filepath.Join(data, "publishers.json")); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "release.yaml"), released, 0o644); err != nil {
		return err
	}
	// The filesystem pass skips this directory, so its vulnerability and
	// plaintext-secret scan is here; the render keeps every config check.
	for _, args := range [][]string{
		{"fs", "--scanners", "vuln,secret", "--ignore-unfixed", "--exit-code", "1", chartDir},
		{"config", "--config-data", data, "--exit-code", "1", dir},
	} {
		cmd := exec.Command("trivy", args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("trivy %s: %w", args[0], err)
		}
	}
	return nil
}

func rootVersion() (string, error) {
	raw, err := os.ReadFile("server/go.mod")
	if err != nil {
		return "", err
	}
	f, err := modfile.ParseLax("server/go.mod", raw, nil)
	if err != nil {
		return "", err
	}
	for _, r := range f.Require {
		if r.Mod.Path == "github.com/open-rails/openrails" {
			return r.Mod.Version, nil
		}
	}
	return "", errors.New("server/go.mod requires no github.com/open-rails/openrails")
}

// publicCommit checks that the proxy resolves version to its own time and
// commit in the public repository.
func publicCommit(version, stamp, hash string) error {
	var info struct {
		Version, Time string
		Origin        struct{ VCS, URL, Hash string }
	}
	client := &http.Client{Timeout: 60 * time.Second}
	var err error
	for try := range 3 {
		var res *http.Response
		if res, err = client.Get("https://proxy.golang.org/github.com/open-rails/openrails/@v/" + version + ".info"); err == nil {
			err = json.NewDecoder(res.Body).Decode(&info)
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				err = errors.New(res.Status)
			}
		}
		if err == nil {
			break
		}
		time.Sleep(time.Duration(try+1) * 2 * time.Second)
	}
	if err != nil {
		return fmt.Errorf("resolve %s: %w", version, err)
	}
	at, err := time.Parse(time.RFC3339, info.Time)
	if err != nil || info.Version != version || at.UTC().Format("20060102150405") != stamp ||
		info.Origin.VCS != "git" || info.Origin.URL != "https://github.com/open-rails/openrails" ||
		!regexp.MustCompile(`^`+hash+`[0-9a-f]{28}$`).MatchString(info.Origin.Hash) {
		return errors.New("chart source candidate did not resolve to its exact public module version and commit")
	}
	return nil
}

func metricsOnClusterIP(rendered string) error {
	found := false
	for _, doc := range strings.Split(rendered, "\n---") {
		if !serviceDoc.MatchString(doc) || !metricsPort.MatchString(doc) {
			continue
		}
		found = true
		if !clusterIP.MatchString(doc) {
			return errors.New("the metrics port is on a Service that is not ClusterIP")
		}
	}
	if !found {
		return errors.New("the chart renders no metrics Service")
	}
	return nil
}

// trustedImages requires every image the render runs to come from one of
// OpenRails' publisher repositories: Trivy's registry policy takes domains
// only.
func trustedImages(rendered, publishers string) error {
	var data struct {
		Repositories []string `json:"openrails_image_repositories"`
	}
	raw, err := os.ReadFile(publishers)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	images := imageLine.FindAllStringSubmatch(rendered, -1)
	if images == nil {
		return errors.New("release chart contains no container images")
	}
	for _, m := range images {
		image, _, _ := strings.Cut(m[1], " #")
		image = strings.Trim(strings.TrimSpace(image), `"'`)
		if image == "" || strings.ContainsAny(image, " \t") {
			return fmt.Errorf("release chart has an invalid image: %s", m[1])
		}
		trusted := false
		for _, repo := range data.Repositories {
			trusted = trusted || strings.HasPrefix(image, repo+":") || strings.HasPrefix(image, repo+"@sha256:")
		}
		if !trusted {
			return fmt.Errorf("release chart uses an untrusted publisher: %s", image)
		}
	}
	return nil
}
