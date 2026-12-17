package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type zentry struct {
	name string
	body string
	mode fs.FileMode // 0 = regular file (or dir if name ends in "/")
}

func buildZip(t *testing.T, entries ...zentry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func extractBytes(t *testing.T, data []byte, lim zipLimits) (string, *extractStats, error) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	stats, err := extractZip(zr, dest, lim)
	return dest, stats, err
}

func requireUploadError(t *testing.T, err error, status int) {
	t.Helper()
	var ue *uploadError
	if !errors.As(err, &ue) {
		t.Fatalf("want *uploadError, got %v", err)
	}
	if ue.Status != status {
		t.Fatalf("status = %d (%s), want %d", ue.Status, ue.Msg, status)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExtractRejectsZipSlip(t *testing.T) {
	for _, name := range []string{
		"../evil.txt",
		"a/../../evil.txt",
		"/etc/evil.txt",
		"..\\evil.txt",
		"a\\..\\..\\evil.txt",
	} {
		t.Run(name, func(t *testing.T) {
			data := buildZip(t, zentry{name: "index.html", body: "x"}, zentry{name: name, body: "pwn"})
			dest, _, err := extractBytes(t, data, defaultZipLimits)
			requireUploadError(t, err, http.StatusBadRequest)
			if _, serr := os.Stat(filepath.Join(filepath.Dir(dest), "evil.txt")); serr == nil {
				t.Fatal("file escaped the extraction dir")
			}
			if entries, _ := os.ReadDir(dest); len(entries) != 0 {
				t.Fatalf("validation should happen before anything is written, found %d entries", len(entries))
			}
		})
	}
}

func TestExtractRejectsSymlinks(t *testing.T) {
	data := buildZip(t,
		zentry{name: "index.html", body: "x"},
		zentry{name: "link", body: "/etc/passwd", mode: fs.ModeSymlink | 0o777},
	)
	_, _, err := extractBytes(t, data, defaultZipLimits)
	requireUploadError(t, err, http.StatusBadRequest)
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("unexpected message: %v", err)
	}
}

func TestExtractLimits(t *testing.T) {
	files := func(n int, size int) []byte {
		es := []zentry{{name: "index.html", body: "x"}}
		for i := 0; i < n; i++ {
			es = append(es, zentry{name: "f" + string(rune('a'+i)) + ".txt", body: strings.Repeat("a", size)})
		}
		return buildZip(t, es...)
	}
	t.Run("entry count", func(t *testing.T) {
		lim := defaultZipLimits
		lim.MaxEntries = 3
		_, _, err := extractBytes(t, files(5, 1), lim)
		requireUploadError(t, err, http.StatusRequestEntityTooLarge)
	})
	t.Run("per file", func(t *testing.T) {
		lim := defaultZipLimits
		lim.MaxFileBytes = 100
		_, _, err := extractBytes(t, files(1, 500), lim)
		requireUploadError(t, err, http.StatusRequestEntityTooLarge)
	})
	t.Run("total", func(t *testing.T) {
		lim := defaultZipLimits
		lim.MaxFileBytes = 100
		lim.MaxTotalBytes = 250
		_, _, err := extractBytes(t, files(5, 90), lim)
		requireUploadError(t, err, http.StatusRequestEntityTooLarge)
	})
	t.Run("lying header is caught by real byte count", func(t *testing.T) {
		data := files(1, 500)
		zr, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		for _, f := range zr.File {
			f.UncompressedSize64 = 1 // header claims tiny
		}
		lim := defaultZipLimits
		lim.MaxFileBytes = 100
		// Go's reader may itself reject the mismatch (400); otherwise our byte
		// counter does (413). Either way it must not extract.
		_, err := extractZip(zr, t.TempDir(), lim)
		var ue *uploadError
		if !errors.As(err, &ue) {
			t.Fatalf("want rejection, got %v", err)
		}
	})
	t.Run("within limits", func(t *testing.T) {
		_, stats, err := extractBytes(t, files(3, 10), defaultZipLimits)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Files != 4 {
			t.Fatalf("files = %d, want 4", stats.Files)
		}
	})
}

func TestExtractStripsSingleWrapper(t *testing.T) {
	data := buildZip(t,
		zentry{name: "__MACOSX/mysite/._index.html", body: "junk"},
		zentry{name: "mysite/", mode: fs.ModeDir | 0o755},
		zentry{name: "mysite/index.html", body: "hello"},
		zentry{name: "mysite/assets/css/a.css", body: "body{}"},
		zentry{name: "mysite/.DS_Store", body: "junk"},
	)
	dest, stats, err := extractBytes(t, data, defaultZipLimits)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Stripped != "mysite" {
		t.Fatalf("stripped = %q", stats.Stripped)
	}
	if got := readFile(t, filepath.Join(dest, "index.html")); got != "hello" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, filepath.Join(dest, "assets/css/a.css")); got != "body{}" {
		t.Fatalf("a.css = %q", got)
	}
	for _, junk := range []string{"__MACOSX", ".DS_Store", "mysite"} {
		if _, err := os.Stat(filepath.Join(dest, junk)); err == nil {
			t.Fatalf("%s should not be extracted", junk)
		}
	}
}

func TestExtractDoesNotStripWhenRootHasFiles(t *testing.T) {
	data := buildZip(t,
		zentry{name: "index.html", body: "hello"},
		zentry{name: "assets/a.css", body: "x"},
	)
	dest, stats, err := extractBytes(t, data, defaultZipLimits)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Stripped != "" {
		t.Fatalf("stripped = %q, want none", stats.Stripped)
	}
	readFile(t, filepath.Join(dest, "assets/a.css"))
}

func TestExtractRequiresRootIndexHTML(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		data := buildZip(t, zentry{name: "about.html", body: "x"})
		_, _, err := extractBytes(t, data, defaultZipLimits)
		requireUploadError(t, err, http.StatusBadRequest)
		if !strings.Contains(err.Error(), "index.html") {
			t.Fatalf("unexpected message: %v", err)
		}
	})
	t.Run("only nested below a stripped wrapper's child", func(t *testing.T) {
		data := buildZip(t, zentry{name: "site/pages/index.html", body: "x"})
		_, _, err := extractBytes(t, data, defaultZipLimits)
		requireUploadError(t, err, http.StatusBadRequest)
	})
	t.Run("empty zip", func(t *testing.T) {
		_, _, err := extractBytes(t, buildZip(t), defaultZipLimits)
		requireUploadError(t, err, http.StatusBadRequest)
	})
}

func TestExtractIgnoresUploadedSiteJSON(t *testing.T) {
	data := buildZip(t,
		zentry{name: "index.html", body: "x"},
		zentry{name: "site.json", body: `{"enabled":true}`},
	)
	dest, _, err := extractBytes(t, data, defaultZipLimits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "site.json")); err == nil {
		t.Fatal("uploaded site.json must not be extracted")
	}
}

// ── handler-level tests ────────────────────────────────────────────────────

type uploadEnv struct {
	sitesDir string
	state    *State
	reconcle chan struct{}
	logger   *log.Logger
}

func newUploadEnv(t *testing.T, site string) *uploadEnv {
	t.Helper()
	dir := t.TempDir()
	env := &uploadEnv{
		sitesDir: dir,
		state:    NewState(dir),
		reconcle: make(chan struct{}, 1),
		logger:   log.New(io.Discard, "", 0),
	}
	if err := os.MkdirAll(filepath.Join(dir, site), 0o755); err != nil {
		t.Fatal(err)
	}
	env.state.AddSite(site)
	if err := os.WriteFile(filepath.Join(dir, site, "index.html"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := SiteConfig{Enabled: true, HasDNS: true, ServeAtWWW: true, ContactEnabled: true, ContactTo: "a@b.c"}
	if err := saveSiteConfig(dir, site, cfg, 0, 0); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *uploadEnv) upload(t *testing.T, site string, zipData []byte, query string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "site.zip")
	_, _ = fw.Write(zipData)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/upload"+query, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	handleUploadSite(e.state, e.sitesDir, 0, 0, e.reconcle, e.logger, rec, req)
	return rec
}

func (e *uploadEnv) leftovers(t *testing.T) []string {
	t.Helper()
	entries, _ := os.ReadDir(e.sitesDir)
	var out []string
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), stagingPrefix) {
			out = append(out, en.Name())
		}
	}
	return out
}

func TestUploadReplacesContentAndPreservesSiteJSON(t *testing.T) {
	const site = "blog.example.com"
	env := newUploadEnv(t, site)
	before := readFile(t, filepath.Join(env.sitesDir, site, "site.json"))

	data := buildZip(t,
		zentry{name: "dist/index.html", body: "new"},
		zentry{name: "dist/about.html", body: "about"},
		zentry{name: "dist/site.json", body: `{"enabled":false}`},
	)
	rec := env.upload(t, site, data, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var resp uploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Files != 2 || resp.Stripped != "dist" {
		t.Fatalf("resp = %+v", resp)
	}

	siteDir := filepath.Join(env.sitesDir, site)
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "new" {
		t.Fatalf("index.html = %q", got)
	}
	if got := readFile(t, filepath.Join(siteDir, "site.json")); got != before {
		t.Fatalf("site.json changed:\nbefore: %s\nafter:  %s", before, got)
	}
	cfg, err := loadSiteConfig(env.sitesDir, site)
	if err != nil || !cfg.Enabled || !cfg.HasDNS || !cfg.ServeAtWWW {
		t.Fatalf("config not preserved: %+v err=%v", cfg, err)
	}
	if got := readFile(t, filepath.Join(env.sitesDir, backupDirName, site, "index.html")); got != "old" {
		t.Fatalf("backup index.html = %q", got)
	}
	if !env.state.hasPrevious(site) {
		t.Fatal("hasPrevious should be true")
	}
	if l := env.leftovers(t); len(l) != 0 {
		t.Fatalf("staging leftovers: %v", l)
	}
	select {
	case <-env.reconcle:
	default:
		t.Fatal("reconcile was not triggered")
	}
}

func TestUploadFailureLeavesSiteUntouched(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)

	for name, data := range map[string][]byte{
		"no index":  buildZip(t, zentry{name: "x.html", body: "x"}),
		"zip slip":  buildZip(t, zentry{name: "index.html", body: "x"}, zentry{name: "../x", body: "x"}),
		"not a zip": []byte("definitely not a zip"),
	} {
		t.Run(name, func(t *testing.T) {
			rec := env.upload(t, site, data, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
			}
			if got := readFile(t, filepath.Join(env.sitesDir, site, "index.html")); got != "old" {
				t.Fatalf("site was modified: %q", got)
			}
			if env.state.hasPrevious(site) {
				t.Fatal("failed upload must not create a backup")
			}
			if l := env.leftovers(t); len(l) != 0 {
				t.Fatalf("staging leftovers: %v", l)
			}
		})
	}
}

func TestUploadUnknownSite(t *testing.T) {
	env := newUploadEnv(t, "example.com")
	rec := env.upload(t, "nope.example.com", buildZip(t, zentry{name: "index.html", body: "x"}), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestUploadOptimizeFlag(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	rec := env.upload(t, site, buildZip(t, zentry{name: "index.html", body: "x"}), "?optimize=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var resp uploadResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Optimize == nil || resp.OptimizeError != "" {
		t.Fatalf("optimize result missing: %s", rec.Body)
	}
}

func TestRestorePreviousSwapsAndKeepsSiteJSON(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)

	if rec := env.upload(t, site, buildZip(t, zentry{name: "index.html", body: "v2"}), ""); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	// Change config after the upload; restore must not roll it back.
	cfg, _ := loadSiteConfig(env.sitesDir, site)
	cfg.ContactTo = "changed@example.com"
	if err := saveSiteConfig(env.sitesDir, site, cfg, 0, 0); err != nil {
		t.Fatal(err)
	}

	restore := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/restore", nil)
		rec := httptest.NewRecorder()
		handleRestoreSite(env.state, env.sitesDir, 0, 0, env.reconcle, env.logger, rec, req)
		return rec
	}
	if rec := restore(); rec.Code != http.StatusNoContent {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	siteDir := filepath.Join(env.sitesDir, site)
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "old" {
		t.Fatalf("index.html = %q, want old", got)
	}
	got, _ := loadSiteConfig(env.sitesDir, site)
	if got.ContactTo != "changed@example.com" || !got.Enabled {
		t.Fatalf("site.json not preserved across restore: %+v", got)
	}
	// Restore is itself undoable: v2 is now the backup.
	if got := readFile(t, filepath.Join(env.sitesDir, backupDirName, site, "index.html")); got != "v2" {
		t.Fatalf("backup = %q, want v2", got)
	}
	if rec := restore(); rec.Code != http.StatusNoContent {
		t.Fatalf("second restore: %d", rec.Code)
	}
	if got := readFile(t, filepath.Join(siteDir, "index.html")); got != "v2" {
		t.Fatalf("index.html = %q, want v2", got)
	}
}

func TestRestoreWithoutBackup(t *testing.T) {
	const site = "example.com"
	env := newUploadEnv(t, site)
	req := httptest.NewRequest(http.MethodPost, "/api/sites/"+site+"/restore", nil)
	rec := httptest.NewRecorder()
	handleRestoreSite(env.state, env.sitesDir, 0, 0, env.reconcle, env.logger, rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestWatcherIgnoresDotDirectories(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"example.com", backupDirName, stagingPrefix + "123"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	state := NewState(dir)
	if err := syncDirectoryState(dir, state); err != nil {
		t.Fatal(err)
	}
	if got := state.AllSiteNames(); len(got) != 1 || got[0] != "example.com" {
		t.Fatalf("sites = %v, want only example.com", got)
	}
}
