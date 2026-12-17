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
	"syscall"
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

// extractOpts selects replace vs merge behaviour.
type extractOpts struct {
	// Overwrite lets entries replace files already present in dest (merge mode,
	// where dest starts as a copy of the live site).
	Overwrite bool
	// RequireIndex demands index.html at the root of the zip (replace mode).
	RequireIndex bool
	// NoStrip disables wrapper-folder stripping, for zips we built ourselves
	// from loose files, whose paths are already final.
	NoStrip bool
}

var replaceOpts = extractOpts{RequireIndex: true}

// zipKind classifies an archive by what it contains.
type zipKind int

const (
	kindOther   zipKind = iota // no index.html and not just images
	kindFull                   // index.html plus files under assets/images/
	kindContent                // index.html, nothing under assets/images/
	kindImages                 // only files under assets/images/
)

// imagesPrefix is the folder the plugin/optimizer use for images.
const imagesPrefix = "assets/images/"

// zipPlan is the validated, normalised view of an archive.
type zipPlan struct {
	items    []zipItem
	stripped string
	hasIndex bool
	kind     zipKind
}

// planZip validates every entry (before anything is written), enforces the
// entry-count and per-file limits, rejects symlinks and path traversal, strips
// a single wrapping top-level folder, drops OS metadata and a root-level
// site.json, and classifies the archive.
func planZip(zr *zip.Reader, lim zipLimits, noStrip bool) (*zipPlan, error) {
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
	plan := &zipPlan{}
	tops := map[string]bool{}
	rootFile := false
	for _, it := range items {
		top, _, nested := strings.Cut(it.rel, "/")
		tops[top] = true
		if !nested && !it.isDir {
			rootFile = true
		}
	}
	wrapper := ""
	if !noStrip && len(tops) == 1 && !rootFile {
		for t := range tops {
			wrapper = t
		}
		// Only treat the folder as a wrapper if the site's index.html is directly
		// inside it. Otherwise it is real structure (e.g. a zip holding just
		// "assets/images/...").
		wrapped := false
		for _, it := range items {
			if it.rel == wrapper+"/index.html" && !it.isDir {
				wrapped = true
			}
		}
		if !wrapped {
			wrapper = ""
		}
	}
	if wrapper != "" {
		plan.stripped = wrapper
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

	files, underImages := 0, 0
	for _, it := range items {
		if it.isDir {
			continue
		}
		files++
		if it.rel == "index.html" {
			plan.hasIndex = true
		}
		if strings.HasPrefix(it.rel, imagesPrefix) {
			underImages++
		}
	}
	switch {
	case plan.hasIndex && underImages > 0:
		plan.kind = kindFull
	case plan.hasIndex:
		plan.kind = kindContent
	case files > 0 && underImages == files:
		plan.kind = kindImages
	default:
		plan.kind = kindOther
	}
	plan.items = items
	return plan, nil
}

// extractZip safely extracts zr into dest (which must already exist). See
// planZip for the validation it performs; with opts.RequireIndex it also
// demands index.html at the root.
func extractZip(zr *zip.Reader, dest string, lim zipLimits, opts extractOpts) (*extractStats, error) {
	plan, err := planZip(zr, lim, opts.NoStrip)
	if err != nil {
		return nil, err
	}
	if opts.RequireIndex && !plan.hasIndex {
		return nil, badZip("the zip must contain index.html at its top level")
	}
	items := plan.items
	stats := &extractStats{Stripped: plan.stripped}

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
			if opts.Overwrite {
				return nil, badZip("%q conflicts with an existing file in the site", it.rel)
			}
			return nil, fmt.Errorf("creating directory for %q: %w", it.rel, err)
		}
		n, err := extractFile(it.f, target, lim.MaxFileBytes, lim.MaxTotalBytes-stats.Bytes, opts.Overwrite)
		if err != nil {
			var ue *uploadError
			if errors.As(err, &ue) {
				return nil, err
			}
			if errors.Is(err, fs.ErrExist) {
				return nil, badZip("duplicate or conflicting entry %q", it.rel)
			}
			if opts.Overwrite && errors.Is(err, syscall.EISDIR) {
				return nil, badZip("%q conflicts with an existing folder in the site", it.rel)
			}
			return nil, fmt.Errorf("extracting %q: %w", it.rel, err)
		}
		stats.Bytes += n
		stats.Files++
	}
	return stats, nil
}

func extractFile(f *zip.File, target string, maxFile, remaining int64, overwrite bool) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, badZip("cannot read %q: %v", f.Name, err)
	}
	defer rc.Close()

	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if overwrite {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	out, err := os.OpenFile(target, flags, 0o644)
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

// siteSwapMu serialises uploads, merges and restores so two of them can't
// interleave their renames or lose each other's changes.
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
//
// Callers must hold siteSwapMu.
func swapSiteContents(sitesDir, site, staged string, uid, gid int) error {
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
	siteSwapMu.Lock()
	defer siteSwapMu.Unlock()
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

// defaultLooseDir is where loose (non-zip) files are placed unless the client
// says otherwise; it matches the layout the image optimizer expects.
const defaultLooseDir = "assets/images"

// receiveUpload streams the multipart "file" parts into a temp zip inside
// sitesDir and returns its path. A single .zip is stored as-is; anything else
// is treated as loose files and packed into a zip under looseDir. loose
// reports which case it was.
func receiveUpload(w http.ResponseWriter, r *http.Request, sitesDir, looseDir string, lim zipLimits) (zipPath string, loose bool, err error) {
	r.Body = http.MaxBytesReader(w, r.Body, lim.MaxUploadBytes+(1<<20))
	mr, err := r.MultipartReader()
	if err != nil {
		return "", false, badZip("expected a multipart/form-data upload")
	}
	tmp, err := os.CreateTemp(sitesDir, stagingPrefix+"zip-")
	if err != nil {
		return "", false, err
	}
	fail := func(e error) (string, bool, error) {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", false, e
	}

	var zw *zip.Writer // set once we know we have loose files
	count, remaining := 0, lim.MaxUploadBytes
	sawZip := false
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			return fail(perr)
		}
		if part.FormName() != "file" {
			continue
		}
		count++
		name := strings.ReplaceAll(part.FileName(), "\\", "/")
		if strings.HasSuffix(strings.ToLower(name), ".zip") {
			if count > 1 || zw != nil {
				return fail(badZip("upload either one zip or loose files, not both"))
			}
			sawZip = true
			n, cerr := io.Copy(tmp, io.LimitReader(part, remaining+1))
			if cerr != nil {
				return fail(cerr)
			}
			if n > remaining {
				return fail(tooLarge("upload is too large (limit %d MB)", lim.MaxUploadBytes>>20))
			}
			continue
		}
		if sawZip {
			return fail(badZip("upload either one zip or loose files, not both"))
		}
		base := path.Base(name)
		if base == "." || base == "/" || base == ".." || base == "" {
			return fail(badZip("invalid file name %q", part.FileName()))
		}
		if zw == nil {
			zw = zip.NewWriter(tmp)
		}
		entry := base
		if looseDir != "" {
			entry = looseDir + "/" + base
		}
		fw, cerr := zw.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Deflate})
		if cerr != nil {
			return fail(cerr)
		}
		n, cerr := io.Copy(fw, io.LimitReader(part, remaining+1))
		if cerr != nil {
			return fail(cerr)
		}
		remaining -= n
		if remaining < 0 {
			return fail(tooLarge("upload is too large (limit %d MB)", lim.MaxUploadBytes>>20))
		}
	}
	if count == 0 {
		return fail(badZip("no \"file\" field in upload"))
	}
	if zw != nil {
		if cerr := zw.Close(); cerr != nil {
			return fail(cerr)
		}
	}
	if cerr := tmp.Close(); cerr != nil {
		_ = os.Remove(tmp.Name())
		return "", false, cerr
	}
	return tmp.Name(), zw != nil, nil
}

// uploadResponse is the JSON body of a successful upload.
type uploadResponse struct {
	extractStats
	Mode          string          `json:"mode"`
	Optimize      *OptimizeResult `json:"optimize,omitempty"`
	OptimizeError string          `json:"optimize_error,omitempty"`
}

// handleUploadSite replaces a site's contents with an uploaded zip.
// POST /api/sites/{host}/upload[?mode=auto|replace|merge&optimize=1&dir=assets/images]
// (multipart, one or more "file" parts: a single .zip, or loose files).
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
	q := r.URL.Query()

	mode := q.Get("mode")
	if mode != "" && mode != "auto" && mode != "merge" && mode != "replace" {
		jsonError(w, `mode must be "auto", "replace" or "merge"`, http.StatusBadRequest)
		return
	}
	looseDir := defaultLooseDir
	if q.Has("dir") {
		looseDir = q.Get("dir")
	}
	if looseDir != "" {
		clean, derr := cleanZipName(looseDir)
		if derr != nil {
			writeUploadError(logger, w, "upload", derr)
			return
		}
		looseDir = clean
	}

	zipPath, loose, err := receiveUpload(w, r, sitesDir, looseDir, lim)
	if err != nil {
		writeUploadError(logger, w, "upload", err)
		return
	}
	defer os.Remove(zipPath)

	optimize := q.Get("optimize") == "1" || q.Get("optimize") == "true"
	resp, err := installZip(sitesDir, site, zipPath, installOpts{Mode: mode, Loose: loose, Optimize: optimize}, fileUID, fileGID, lim, logger)
	if err != nil {
		writeUploadError(logger, w, "upload", err)
		return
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

// installOpts selects how installZip applies an archive.
type installOpts struct {
	// Mode is "" or "auto" (decide from the zip's contents), "replace"
	// (everything is swapped; index.html required) or "merge" (lay files over
	// the live site).
	Mode     string
	Loose    bool // archive was built from loose files; don't strip a wrapper
	Optimize bool // run image optimization afterwards
}

// Outcomes reported in uploadResponse.Mode.
const (
	outcomeReplaced   = "replaced"
	outcomeKeptImages = "replaced, kept existing images"
	outcomeMerged     = "merged"
)

// resolveMode turns a requested mode into what will actually happen.
func resolveMode(requested string, plan *zipPlan, loose bool) (string, error) {
	switch {
	case loose, requested == "merge":
		return outcomeMerged, nil
	case requested == "replace":
		return outcomeReplaced, nil
	}
	// auto
	switch plan.kind {
	case kindFull:
		return outcomeReplaced, nil
	case kindContent:
		return outcomeKeptImages, nil
	case kindImages:
		return outcomeMerged, nil
	}
	return "", badZip("the zip has no index.html at its top level and isn't only images (assets/images/…). To add files to the existing site, choose \"Add to existing files\".")
}

// installZip extracts the zip at zipPath into a staging directory, then swaps
// it in as the site's contents (keeping one backup) and optionally optimizes
// images. In merge mode the staging directory starts as a copy of the live site
// and the zip's files are laid over it; otherwise it starts empty and the zip
// must contain index.html. The caller triggers reconcile. Errors are safe to
// show to clients when they are *uploadError.
func installZip(sitesDir, site, zipPath string, opt installOpts, uid, gid int, lim zipLimits, logger *log.Logger) (*uploadResponse, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, badZip("file is not a valid zip archive")
	}
	defer zr.Close()

	plan, err := planZip(&zr.Reader, lim, opt.Loose)
	if err != nil {
		return nil, err
	}
	outcome, err := resolveMode(opt.Mode, plan, opt.Loose)
	if err != nil {
		return nil, err
	}

	siteSwapMu.Lock()
	defer siteSwapMu.Unlock()

	staged, err := os.MkdirTemp(sitesDir, stagingPrefix)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staged) // no-op once renamed into place

	var opts extractOpts
	switch outcome {
	case outcomeMerged:
		if err := copySiteTree(filepath.Join(sitesDir, site), staged); err != nil {
			return nil, fmt.Errorf("copying current site: %w", err)
		}
		opts = extractOpts{Overwrite: true}
	case outcomeKeptImages:
		// New content, but the images already on the site stay unless the zip
		// brings its own (it can't: kindContent has none).
		oldImages := filepath.Join(sitesDir, site, filepath.FromSlash(strings.TrimSuffix(imagesPrefix, "/")))
		if fi, serr := os.Stat(oldImages); serr == nil && fi.IsDir() {
			newImages := filepath.Join(staged, filepath.FromSlash(strings.TrimSuffix(imagesPrefix, "/")))
			if err := os.MkdirAll(newImages, 0o755); err != nil {
				return nil, err
			}
			if err := copySiteTree(oldImages, newImages); err != nil {
				return nil, fmt.Errorf("keeping existing images: %w", err)
			}
		}
		opts = extractOpts{Overwrite: true, RequireIndex: true}
	default:
		opts = replaceOpts
	}
	opts.NoStrip = opt.Loose
	stats, err := extractZip(&zr.Reader, staged, lim, opts)
	if err != nil {
		return nil, err
	}
	if err := swapSiteContents(sitesDir, site, staged, uid, gid); err != nil {
		return nil, err
	}
	logger.Printf("upload: %s %s with %d files (%d bytes)", site, outcome, stats.Files, stats.Bytes)

	resp := &uploadResponse{extractStats: *stats, Mode: outcome}
	if opt.Optimize {
		res, oerr := optimizeSiteImages(sitesDir, site, uid, gid)
		if oerr != nil {
			logger.Printf("upload: optimize images for %q failed: %v", site, oerr)
			resp.OptimizeError = oerr.Error()
		} else {
			resp.Optimize = res
		}
	}
	return resp, nil
}

// copySiteTree copies the regular files and directories of src into dst,
// skipping site.json (the swap carries it over) and anything that isn't a
// plain file or directory.
func copySiteTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil || rel == "." {
			return err
		}
		if rel == "site.json" {
			return nil
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, in); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
		return nil
	})
}
