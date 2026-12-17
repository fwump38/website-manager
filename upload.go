package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// stagingPrefix names temporary directories/files created inside sitesDir
	// during an upload. The leading dot makes the watcher ignore them.
	stagingPrefix = ".staging-"
	// backupDirName is the directory inside sitesDir that holds one previous
	// version per site at <sitesDir>/.previous/<site>. It lives outside the
	// site folder so it is never under Caddy's document root.
	backupDirName = ".previous"
)

// zipLimits bounds what a single upload may consume.
type zipLimits struct {
	MaxUploadBytes int64 // size of the zip file itself
	MaxTotalBytes  int64 // sum of all extracted file sizes
	MaxFileBytes   int64 // largest single extracted file
	MaxEntries     int   // number of zip entries
}

var defaultZipLimits = zipLimits{
	MaxUploadBytes: 200 << 20,
	MaxTotalBytes:  500 << 20,
	MaxFileBytes:   100 << 20,
	MaxEntries:     10000,
}

// uploadError is an error that is safe to show to the client.
type uploadError struct {
	Status int
	Msg    string
}

func (e *uploadError) Error() string { return e.Msg }

func badZip(format string, a ...any) error {
	return &uploadError{Status: http.StatusBadRequest, Msg: fmt.Sprintf(format, a...)}
}

func tooLarge(format string, a ...any) error {
	return &uploadError{Status: http.StatusRequestEntityTooLarge, Msg: fmt.Sprintf(format, a...)}
}

// extractStats describes a completed extraction.
type extractStats struct {
	Files    int    `json:"files"`
	Bytes    int64  `json:"bytes"`
	Stripped string `json:"stripped_folder,omitempty"`
}

type zipItem struct {
	f     *zip.File
	rel   string // slash-separated, relative to the extraction root, after stripping
	isDir bool
}

// isIgnoredZipPath reports whether an entry is OS metadata that should never
// be deployed.
func isIgnoredZipPath(p string) bool {
	parts := strings.Split(p, "/")
	if parts[0] == "__MACOSX" {
		return true
	}
	return parts[len(parts)-1] == ".DS_Store"
}

// cleanZipName validates an entry name and returns its cleaned,
// slash-separated form. It rejects absolute paths, ".." components, NUL bytes
// and anything filepath.IsLocal considers non-local.
func cleanZipName(name string) (string, error) {
	n := strings.ReplaceAll(name, "\\", "/")
	if n == "" || strings.ContainsRune(n, 0) {
		return "", badZip("invalid entry name %q", name)
	}
	if strings.HasPrefix(n, "/") {
		return "", badZip("entry %q has an absolute path", name)
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." {
			return "", badZip("entry %q escapes the site folder", name)
		}
	}
	clean := path.Clean(n)
	if clean == "." {
		return "", nil // the root directory entry itself
	}
	if !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", badZip("entry %q escapes the site folder", name)
	}
	return clean, nil
}

// extractZip safely extracts zr into dest (which must already exist and be
// empty). It enforces lim, rejects symlinks and path traversal, strips a single
// wrapping top-level folder, ignores OS metadata and a root-level site.json,
// and requires index.html at the root.
func extractZip(zr *zip.Reader, dest string, lim zipLimits) (*extractStats, error) {
	if len(zr.File) > lim.MaxEntries {
		return nil, tooLarge("zip has too many entries (%d, limit %d)", len(zr.File), lim.MaxEntries)
	}

	// Pass 1: validate every entry before writing anything.
	var items []zipItem
	for _, f := range zr.File {
		mode := f.Mode()
		if mode&fs.ModeSymlink != 0 {
			return nil, badZip("entry %q is a symbolic link; symlinks are not allowed", f.Name)
		}
		if !mode.IsRegular() && !mode.IsDir() {
			return nil, badZip("entry %q is not a regular file or directory", f.Name)
		}
		rel, err := cleanZipName(f.Name)
		if err != nil {
			return nil, err
		}
		if rel == "" || isIgnoredZipPath(rel) {
			continue
		}
		isDir := mode.IsDir() || strings.HasSuffix(f.Name, "/")
		if !isDir && f.UncompressedSize64 > uint64(lim.MaxFileBytes) {
			return nil, tooLarge("file %q is too large (limit %d MB)", rel, lim.MaxFileBytes>>20)
		}
		items = append(items, zipItem{f: f, rel: rel, isDir: isDir})
	}

	// Strip a single top-level wrapper folder (e.g. "mysite/index.html").
	stats := &extractStats{}
	tops := map[string]bool{}
	rootFile := false
	for _, it := range items {
		top, _, nested := strings.Cut(it.rel, "/")
		tops[top] = true
		if !nested && !it.isDir {
			rootFile = true
		}
	}
	if len(tops) == 1 && !rootFile {
		var wrapper string
		for t := range tops {
			wrapper = t
		}
		stats.Stripped = wrapper
		stripped := items[:0:0]
		for _, it := range items {
			rel := strings.TrimPrefix(it.rel, wrapper)
			rel = strings.TrimPrefix(rel, "/")
			if rel == "" {
				continue
			}
			it.rel = rel
			stripped = append(stripped, it)
		}
		items = stripped
	}

	// Never let an upload overwrite the site's config.
	kept := items[:0:0]
	for _, it := range items {
		if it.rel == "site.json" {
			continue
		}
		kept = append(kept, it)
	}
	items = kept

	hasIndex := false
	for _, it := range items {
		if it.rel == "index.html" && !it.isDir {
			hasIndex = true
			break
		}
	}
	if !hasIndex {
		return nil, badZip("the zip must contain index.html at its top level")
	}

	// Pass 2: extract, counting real bytes rather than trusting headers.
	for _, it := range items {
		target := filepath.Join(dest, filepath.FromSlash(it.rel))
		if it.isDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return nil, fmt.Errorf("creating %q: %w", it.rel, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, fmt.Errorf("creating directory for %q: %w", it.rel, err)
		}
		n, err := extractFile(it.f, target, lim.MaxFileBytes, lim.MaxTotalBytes-stats.Bytes)
		if err != nil {
			var ue *uploadError
			if errors.As(err, &ue) {
				return nil, err
			}
			if errors.Is(err, fs.ErrExist) {
				return nil, badZip("duplicate or conflicting entry %q", it.rel)
			}
			return nil, fmt.Errorf("extracting %q: %w", it.rel, err)
		}
		stats.Bytes += n
		stats.Files++
	}
	return stats, nil
}

func extractFile(f *zip.File, target string, maxFile, remaining int64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, badZip("cannot read %q: %v", f.Name, err)
	}
	defer rc.Close()

	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	limit := maxFile
	if remaining < limit {
		limit = remaining
	}
	n, err := io.Copy(out, io.LimitReader(rc, limit+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, badZip("cannot read %q: %v", f.Name, err)
	}
	if n > maxFile {
		return n, tooLarge("file %q is too large (limit %d MB)", f.Name, maxFile>>20)
	}
	if n > remaining {
		return n, tooLarge("extracted size exceeds the limit")
	}
	return n, nil
}

// siteSwapMu serialises directory swaps so two uploads/restores for the same
// site can't interleave their renames.
var siteSwapMu sync.Mutex

func chownTree(root string, uid, gid int) {
	if uid == 0 && gid == 0 {
		return
	}
	_ = filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err == nil {
			_ = os.Lchown(p, uid, gid)
		}
		return nil
	})
}

// swapSiteContents replaces the site folder with staged (a directory inside
// sitesDir) and keeps the old contents as the single backup. site.json is
// copied from the live site into staged so the enabled flag, DNS state and
// aliases survive. Both renames are on the same filesystem. On failure the old
// site folder is put back.
func swapSiteContents(sitesDir, site, staged string, uid, gid int) error {
	siteSwapMu.Lock()
	defer siteSwapMu.Unlock()

	siteDir := filepath.Join(sitesDir, site)
	cfg, err := os.ReadFile(filepath.Join(siteDir, "site.json"))
	switch {
	case err == nil:
		if err := os.WriteFile(filepath.Join(staged, "site.json"), cfg, 0o644); err != nil {
			return fmt.Errorf("preserving site.json: %w", err)
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("reading site.json: %w", err)
	}
	chownTree(staged, uid, gid)

	backupRoot := filepath.Join(sitesDir, backupDirName)
	if err := os.MkdirAll(backupRoot, 0o755); err != nil {
		return fmt.Errorf("creating backup dir: %w", err)
	}
	if uid != 0 || gid != 0 {
		_ = os.Chown(backupRoot, uid, gid)
	}
	backup := filepath.Join(backupRoot, site)
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("removing old backup: %w", err)
	}
	if err := os.Rename(siteDir, backup); err != nil {
		return fmt.Errorf("moving current site aside: %w", err)
	}
	if err := os.Rename(staged, siteDir); err != nil {
		if rerr := os.Rename(backup, siteDir); rerr != nil {
			return fmt.Errorf("installing new site failed (%v) and rollback failed: %w", err, rerr)
		}
		return fmt.Errorf("installing new site: %w", err)
	}
	return nil
}

var errNoBackup = &uploadError{Status: http.StatusNotFound, Msg: "no previous version to restore"}

// restorePrevious swaps the backup back in. The version being replaced becomes
// the new backup, so a restore can itself be undone. site.json is kept.
func restorePrevious(sitesDir, site string, uid, gid int) error {
	backup := filepath.Join(sitesDir, backupDirName, site)
	if fi, err := os.Stat(backup); err != nil || !fi.IsDir() {
		return errNoBackup
	}
	staged, err := os.MkdirTemp(sitesDir, stagingPrefix+"restore-")
	if err != nil {
		return err
	}
	if err := os.Remove(staged); err != nil {
		return err
	}
	if err := os.Rename(backup, staged); err != nil {
		return err
	}
	if err := swapSiteContents(sitesDir, site, staged, uid, gid); err != nil {
		_ = os.Rename(staged, backup) // put the backup back
		return err
	}
	return nil
}

// siteNameFromAPIPath extracts the site name from /api/sites/<name>/<action>.
func siteNameFromAPIPath(p, action string) (string, bool) {
	trimmed := strings.TrimPrefix(p, "/api/sites/")
	name := strings.TrimSuffix(trimmed, "/"+action)
	if name == "" || name == trimmed {
		return "", false
	}
	decoded, err := url.PathUnescape(name)
	if err != nil || decoded == "" {
		return "", false
	}
	return decoded, true
}

func knownSite(state *State, name string) bool {
	for _, s := range state.AllSiteNames() {
		if s == name {
			return true
		}
	}
	return false
}

func writeUploadError(logger *log.Logger, w http.ResponseWriter, what string, err error) {
	var ue *uploadError
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &ue):
		jsonError(w, ue.Msg, ue.Status)
	case errors.As(err, &mbe):
		jsonError(w, fmt.Sprintf("upload is too large (limit %d MB)", defaultZipLimits.MaxUploadBytes>>20), http.StatusRequestEntityTooLarge)
	default:
		logger.Printf("%s failed: %v", what, err)
		jsonError(w, what+" failed", http.StatusInternalServerError)
	}
}

// receiveZip streams the "file" part of a multipart body into a temp file
// inside sitesDir and returns its path.
func receiveZip(w http.ResponseWriter, r *http.Request, sitesDir string, lim zipLimits) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, lim.MaxUploadBytes+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		return "", badZip("expected a multipart/form-data upload")
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return "", badZip("no \"file\" field in upload")
		}
		if err != nil {
			return "", err
		}
		if part.FormName() != "file" {
			continue
		}
		tmp, err := os.CreateTemp(sitesDir, stagingPrefix+"zip-")
		if err != nil {
			return "", err
		}
		n, err := io.Copy(tmp, io.LimitReader(part, lim.MaxUploadBytes+1))
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil && n > lim.MaxUploadBytes {
			err = tooLarge("upload is too large (limit %d MB)", lim.MaxUploadBytes>>20)
		}
		if err != nil {
			_ = os.Remove(tmp.Name())
			return "", err
		}
		return tmp.Name(), nil
	}
}

// uploadResponse is the JSON body of a successful upload.
type uploadResponse struct {
	extractStats
	Optimize      *OptimizeResult `json:"optimize,omitempty"`
	OptimizeError string          `json:"optimize_error,omitempty"`
}

// handleUploadSite replaces a site's contents with an uploaded zip.
// POST /api/sites/{host}/upload[?optimize=1] (multipart, field "file").
func handleUploadSite(state *State, sitesDir string, fileUID, fileGID int, reconcileCh chan<- struct{}, logger *log.Logger, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	site, ok := siteNameFromAPIPath(r.URL.Path, "upload")
	if !ok {
		http.Error(w, "site name required", http.StatusBadRequest)
		return
	}
	if !knownSite(state, site) {
		jsonError(w, "site not found", http.StatusNotFound)
		return
	}
	lim := defaultZipLimits

	zipPath, err := receiveZip(w, r, sitesDir, lim)
	if err != nil {
		writeUploadError(logger, w, "upload", err)
		return
	}
	defer os.Remove(zipPath)

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		jsonError(w, "file is not a valid zip archive", http.StatusBadRequest)
		return
	}
	defer zr.Close()

	staged, err := os.MkdirTemp(sitesDir, stagingPrefix)
	if err != nil {
		writeUploadError(logger, w, "upload", err)
		return
	}
	defer os.RemoveAll(staged) // no-op once renamed into place

	stats, err := extractZip(&zr.Reader, staged, lim)
	if err != nil {
		writeUploadError(logger, w, "extract", err)
		return
	}
	if err := swapSiteContents(sitesDir, site, staged, fileUID, fileGID); err != nil {
		writeUploadError(logger, w, "install", err)
		return
	}
	logger.Printf("upload: %s replaced with %d files (%d bytes)", site, stats.Files, stats.Bytes)

	resp := uploadResponse{extractStats: *stats}
	if q := r.URL.Query().Get("optimize"); q == "1" || q == "true" {
		res, oerr := optimizeSiteImages(sitesDir, site, fileUID, fileGID)
		if oerr != nil {
			logger.Printf("upload: optimize images for %q failed: %v", site, oerr)
			resp.OptimizeError = oerr.Error()
		} else {
			resp.Optimize = res
		}
	}

	sendReconcile(reconcileCh)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleRestoreSite swaps the previous version back in.
// POST /api/sites/{host}/restore.
func handleRestoreSite(state *State, sitesDir string, fileUID, fileGID int, reconcileCh chan<- struct{}, logger *log.Logger, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	site, ok := siteNameFromAPIPath(r.URL.Path, "restore")
	if !ok {
		http.Error(w, "site name required", http.StatusBadRequest)
		return
	}
	if !knownSite(state, site) {
		jsonError(w, "site not found", http.StatusNotFound)
		return
	}
	if err := restorePrevious(sitesDir, site, fileUID, fileGID); err != nil {
		writeUploadError(logger, w, "restore", err)
		return
	}
	logger.Printf("restore: %s reverted to previous version", site)
	sendReconcile(reconcileCh)
	w.WriteHeader(http.StatusNoContent)
}
