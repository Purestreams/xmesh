package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Purestreams/xmesh/internal/auth"
)

const (
	windowsVersion = "7.25.6"
	windowsAsset   = "v2rayN-windows-64.zip"
	windowsDigest  = "9b94718c2a214a246b04dec84b9a27f1f0ced8489c2dd25eb80a0fbb806bd13f"
)

type windowsCache struct {
	mu       sync.Mutex
	verified os.FileInfo
	digest   string
}

func (s *Server) windowsName() string {
	day := s.now().UTC().Add(8 * time.Hour).Format(time.DateOnly)
	token := auth.Derive(s.cfg.sessionKey(), "v2rayN-windows", day)
	// Keep letters from the base64url HMAC. Encode any remaining nonletters
	// as letters so the length stays fixed even for unusual digests.
	name := []byte(token[:24])
	for i, c := range name {
		if c < 'A' || c > 'Z' && c < 'a' || c > 'z' {
			name[i] = 'a' + c%26
		}
	}
	return string(name) + ".zip"
}

func (s *Server) windowsURL() string {
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/downloads/" + s.windowsName()
}

func (s *Server) downloadWindows(w http.ResponseWriter, r *http.Request) {
	s.serveWindows(w, r, windowsDigest)
}

func (s *Server) serveWindows(w http.ResponseWriter, r *http.Request, digest string) {
	w.Header().Set("Cache-Control", "private, no-store")
	name := s.windowsName()
	if r.PathValue("name") != name {
		http.NotFound(w, r)
		return
	}
	file, err := s.openWindows(r, digest)
	if err != nil {
		s.logger.Error("prepare Windows client", "error", err)
		http.Error(w, "Windows client unavailable", http.StatusBadGateway)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	http.ServeContent(w, r, name, time.Time{}, file)
}

func (s *Server) openWindows(r *http.Request, digest string) (*os.File, error) {
	dir := s.cfg.ReleaseDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(s.cfg.StatePath), "releases")
	}
	provider := &Server{
		cfg: Config{
			ReleaseDir:     filepath.Join(dir, "v2rayN"),
			ReleaseVersion: windowsVersion,
			ReleaseBaseURL: "https://github.com/2dust/v2rayN/releases/download",
		},
		releaseHTTPClient: s.releaseHTTPClient,
	}
	path := filepath.Join(provider.releaseDirectory(), windowsAsset)
	cache := &s.windows
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if f, err := os.Open(path); err == nil {
		info, err := f.Stat()
		if err == nil && info.Mode().IsRegular() {
			if old := cache.verified; old != nil && cache.digest == digest && os.SameFile(old, info) && old.Size() == info.Size() && old.ModTime().Equal(info.ModTime()) {
				return f, nil
			}
			hash := sha256.New()
			if _, err := io.Copy(hash, f); err == nil && hex.EncodeToString(hash.Sum(nil)) == digest {
				if _, err = f.Seek(0, io.SeekStart); err == nil {
					cache.verified, cache.digest = info, digest
					return f, nil
				}
			}
		}
		f.Close()
	}
	if err := provider.fetchReleaseAsset(r.Context(), windowsAsset, digest, 256<<20); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err == nil {
		cache.verified, _ = f.Stat()
		cache.digest = digest
	}
	return f, err
}
