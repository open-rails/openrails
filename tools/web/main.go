// Command web builds the browser applications, each from a fresh billing-ui
// build:
//
//	go -C tools run ./web console [DIR]   the admin console (default web/console/dist)
//	go -C tools run ./web pay [DIR]       the payment page (default web/pay/dist)
//	go -C tools run ./web release VERSION DIR
//	go -C tools run ./web smoke -binary PATH -report FILE [-target OS_ARCH]
//
// release builds both applications from one frozen checkout, which the
// binary embeds, and writes billing-ui's npm archive and the payment page's
// archive to DIR for the GitHub release. smoke boots a built binary and reads
// its embedded checkout page. Relative paths are from the repository's top
// level.
package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const usage = "usage: go -C tools run ./web console [DIR] | pay [DIR] | release VERSION DIR | smoke -binary PATH -report FILE [-target OS_ARCH]"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "web:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("not in a checkout: %w", err)
	}
	if err := os.Chdir(strings.TrimSpace(string(top))); err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	out := func(fallback string) string {
		if len(args) > 1 {
			return args[1]
		}
		return fallback
	}
	switch {
	case args[0] == "console" && len(args) <= 2:
		return app("web/console", out("web/console/dist"), false)
	case args[0] == "pay" && len(args) <= 2:
		return app("web/pay", out("web/pay/dist"), true)
	case args[0] == "release" && len(args) == 3:
		return release(strings.TrimPrefix(args[1], "v"), args[2])
	case args[0] == "smoke":
		return smoke(args[1:])
	}
	return errors.New(usage)
}

// app builds billing-ui (and billing-admin for console) and then dir's
// application into out. fresh reinstalls dir's packages: a path dependency is
// copied in at install, and pnpm keeps a copy it thinks current.
func app(dir, out string, fresh bool) error {
	if err := billingUI(); err != nil {
		return err
	}
	if dir == "web/console" {
		if err := billingAdmin(); err != nil {
			return err
		}
	}
	if fresh {
		if err := os.RemoveAll(filepath.Join(dir, "node_modules")); err != nil {
			return err
		}
	}
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if err := pnpm(dir, "install", "--frozen-lockfile", "--ignore-scripts"); err != nil {
		return err
	}
	if err := pnpm(dir, "run", "build", "--outDir", out, "--emptyOutDir"); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(out, "index.html")); err != nil {
		return err
	}
	fmt.Println("built:", out)
	return nil
}

func billingUI() error {
	if err := pnpm("web/billing-ui", "install", "--frozen-lockfile", "--ignore-scripts"); err != nil {
		return err
	}
	return pnpm("web/billing-ui", "run", "build")
}

func billingAdmin() error {
	if err := pnpm("web/billing-admin", "install", "--frozen-lockfile", "--ignore-scripts"); err != nil {
		return err
	}
	return pnpm("web/billing-admin", "run", "build")
}

// release builds billing-ui and billing-admin once, both applications from them
// in a frozen checkout (a release never ships a console-only binary), and writes
// openrails-billing-ui-VERSION.tgz, openrails-billing-admin-VERSION.tgz, and
// openrails-pay-VERSION.tar.gz to dir.
func release(version, dir string) error {
	frozen := func() error {
		if exec.Command("git", "diff", "--quiet", "HEAD", "--", "web").Run() != nil {
			return errors.New("release frontend sources must be a frozen checkout")
		}
		return nil
	}
	if err := frozen(); err != nil {
		return err
	}
	if err := billingUI(); err != nil {
		return err
	}
	if err := billingAdmin(); err != nil {
		return err
	}
	for _, app := range []string{"web/console", "web/pay"} {
		// --force refreshes the file: dependency on the SDK just built.
		if err := pnpm(app, "install", "--force", "--frozen-lockfile", "--ignore-scripts"); err != nil {
			return err
		}
		if err := pnpm(app, "run", "build"); err != nil {
			return err
		}
		if info, err := os.Stat(filepath.Join(app, "dist", "index.html")); err != nil || info.Size() == 0 {
			return fmt.Errorf("%s built no index.html", app)
		}
	}
	if err := frozen(); err != nil {
		return err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, entry := range []string{"index.js", "client.js", "wire.js", "index.d.ts"} {
		if info, err := os.Stat(filepath.Join("web/billing-ui/dist", entry)); err != nil || info.Size() == 0 {
			return fmt.Errorf("billing-ui built no %s", entry)
		}
	}
	for _, entry := range []string{"index.js", "styles.css", "index.d.ts"} {
		if info, err := os.Stat(filepath.Join("web/billing-admin/dist", entry)); err != nil || info.Size() == 0 {
			return fmt.Errorf("billing-admin built no %s", entry)
		}
	}
	if err := packPackage("web/billing-ui", "openrails-billing-ui-"+version+".tgz", version, dir, nil, "package/dist/index.js"); err != nil {
		return err
	}
	rewriteAdminDep := func(raw []byte) ([]byte, error) {
		replaced := strings.Replace(string(raw), `"@openrails/billing-ui": "link:../billing-ui"`, `"@openrails/billing-ui": "`+version+`"`, 1)
		if replaced == string(raw) {
			return nil, errors.New("web/billing-admin/package.json missing link:../billing-ui dependency")
		}
		return []byte(replaced), nil
	}
	if err := packPackage("web/billing-admin", "openrails-billing-admin-"+version+".tgz", version, dir, rewriteAdminDep, "package/dist/index.js", "package/dist/styles.css"); err != nil {
		return err
	}
	// The payment page for hosts that build their own binary on server: its
	// files at the archive's root are Deps.CheckoutAssets.
	return archive("web/pay/dist", filepath.Join(dir, "openrails-pay-"+version+".tar.gz"))
}

// packPackage stamps package.json with version (and any optional rewrite) for
// pnpm pack, restores the checkout's package.json afterward, and checks that
// every required entry is in the produced tarball.
func packPackage(pkgDir, archiveName, version, outDir string, rewrite func([]byte) ([]byte, error), requiredEntries ...string) error {
	manifestPath := filepath.Join(pkgDir, "package.json")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	defer os.WriteFile(manifestPath, manifest, 0o644)
	if rewrite != nil {
		updated, err := rewrite(manifest)
		if err != nil {
			return err
		}
		if err := os.WriteFile(manifestPath, updated, 0o644); err != nil {
			return err
		}
	}
	if err := run1(pkgDir, "npm", "version", version, "--no-git-tag-version", "--allow-same-version"); err != nil {
		return err
	}
	if err := run1(pkgDir, "pnpm", "pack", "--pack-destination", outDir); err != nil {
		return err
	}
	tgz := filepath.Join(outDir, archiveName)
	for _, entry := range requiredEntries {
		if err := hasEntry(tgz, entry); err != nil {
			return err
		}
	}
	return nil
}

// archive writes src's files to a gzipped tar at path, rooted at src.
func archive(src, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	err = tw.AddFS(os.DirFS(src))
	return errors.Join(err, tw.Close(), gz.Close(), f.Close())
}

// hasEntry checks that a gzipped tar holds name.
func hasEntry(path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s holds no %s", path, name)
		}
		if err != nil {
			return err
		}
		if h.Name == name {
			return nil
		}
	}
}

// pnpm runs pnpm in dir. Install just ran with --frozen-lockfile, so pnpm's
// own pre-run check is redundant, and it crashes some pnpm 11 releases.
func pnpm(dir string, args ...string) error {
	if _, err := exec.LookPath("pnpm"); err != nil {
		return errors.New("pnpm is required to build the browser applications")
	}
	if args[0] == "run" {
		args = append([]string{"--config.verify-deps-before-run=false"}, args...)
	}
	return run1(dir, "pnpm", args...)
}

func run1(dir, name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Dir, c.Stdout, c.Stderr = dir, os.Stdout, os.Stderr
	return c.Run()
}
