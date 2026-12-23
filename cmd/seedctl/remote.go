package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
)

// The TLS listener verifies the issuing CA before dispatch. Reserve ios-
// common names for device identities issued by scripts/pair-ios.sh.
func isPhone(r *http.Request) bool {
	return r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && strings.HasPrefix(r.TLS.PeerCertificates[0].Subject.CommonName, "ios-")
}

func (h *handler) registerRemote(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/transfers", h.transfers)
	mux.HandleFunc("GET /v1/transfers/stream", h.transferStream)
	mux.HandleFunc("GET /v1/items", h.listItems)
	mux.HandleFunc("GET /v1/dirs", h.listDirs)
	mux.HandleFunc("POST /v1/torrents/{hash}/start", h.setRunning(true))
	mux.HandleFunc("POST /v1/torrents/{hash}/stop", h.setRunning(false))
	mux.HandleFunc("POST /v1/import", h.importTorrent)
	mux.HandleFunc("POST /v1/items/{id}/enqueue", h.enqueueItem)
}

// Only accept existing directories the picker can list. Do not follow a
// symlink supplied in place of a directory component.
func existingSubdir(root, sub string) bool {
	for component := range strings.SplitSeq(sub, "/") {
		root = filepath.Join(root, component)
		info, err := os.Lstat(root)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func (h *handler) transfers(w http.ResponseWriter, _ *http.Request) {
	rows, err := h.c.Transfers()
	if err != nil {
		http.Error(w, "could not read transfers", 502)
		return
	}
	writeJSON(w, 200, api.TransfersResponse{Transfers: rows, Roots: h.rootNames()})
}

func (h *handler) rootNames() []string {
	roots := make([]string, 0, len(h.roots))
	for name, path := range h.roots {
		if path != "" {
			roots = append(roots, name)
		}
	}
	sort.Strings(roots)
	return roots
}

func (h *handler) setRunning(running bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hash := r.PathValue("hash")
		if _, err := hex.DecodeString(hash); len(hash) != 40 || err != nil {
			http.Error(w, "invalid info hash", 400)
			return
		}
		if err := h.c.SetRunning(strings.ToUpper(hash), running); err != nil {
			http.Error(w, "could not update transfer", 502)
			return
		}
		h.live.notify()
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *handler) destination(r *http.Request) (string, bool) {
	q := r.URL.Query()
	root, sub := q.Get("root"), q.Get("sub")
	dir := ""
	if root != "" || sub != "" {
		dir = h.roots[root]
		if dir == "" || (sub != "" && (!validSubdir(sub) || !existingSubdir(dir, sub))) {
			return "", false
		}
		dir = filepath.Join(dir, sub)
	}
	return dir, true
}

// importTorrent accepts a file from an interactive client. Resolve the
// destination from server-owned roots and derive the hash from the file.
func (h *handler) importTorrent(w http.ResponseWriter, r *http.Request) {
	dir, ok := h.destination(r)
	if !ok {
		http.Error(w, "invalid destination", 400)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		http.Error(w, "file too large", 413)
		return
	}
	if err != nil {
		http.Error(w, "read body", 400)
		return
	}
	h.addFile(w, r, body, dir, nil)
}

func (h *handler) addFile(w http.ResponseWriter, r *http.Request, body []byte, dir string, item *itemsdb.Item) {
	mi, err := metainfo.Load(bytes.NewReader(body))
	if err != nil || len(mi.InfoBytes) == 0 {
		http.Error(w, "invalid torrent", 400)
		return
	}
	if info, err := mi.UnmarshalInfo(); err != nil || info.BestName() == "" || info.PieceLength <= 0 {
		http.Error(w, "invalid torrent info", 400)
		return
	}
	hash := mi.HashInfoBytes().HexString()
	if item != nil {
		if item.InfoHash != "" && !strings.EqualFold(item.InfoHash, hash) {
			http.Error(w, "torrent does not match feed", 422)
			return
		}
		if err := h.saveFeedMeta(r.Context(), item, hash, body); err != nil {
			http.Error(w, "could not save torrent metadata", 500)
			return
		}
	}
	r.Header.Set("X-Info-Hash", hash)
	r.Header.Set("X-Save-Directory", dir)
	r.Header.Set(api.HeaderEnqueueSource, api.EnqueueSourceManual)
	r.Body = io.NopCloser(bytes.NewReader(body))
	h.postTorrent(w, r)
}
