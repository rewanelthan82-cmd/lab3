package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"haystack-fs/internal/haystack"
)

const maxWriteBodyBytes = 25 * 1024 * 1024

// Server implements the Haystack Photo Store HTTP API.
type Server struct {
	cfg   Config
	vm    *haystack.VolumeManager
	cache *PhotoCache
	mux   *http.ServeMux
}

func NewServer(cfg Config, vm *haystack.VolumeManager, cache *PhotoCache) *Server {
	s := &Server{
		cfg:   cfg,
		vm:    vm,
		cache: cache,
		mux:   http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /store/{volume_id}/{cookie}/{photo_id}", s.handleGetPhoto)
	s.mux.HandleFunc("POST /internal/volumes/{volume_id}/photos", s.handleWritePhoto)
	s.mux.HandleFunc("DELETE /internal/volumes/{volume_id}/photos/{photo_id}", s.handleDeletePhoto)
	s.mux.HandleFunc("POST /internal/volumes/{volume_id}/compact", s.handleCompactVolume)
	s.mux.HandleFunc("GET /internal/stats", s.handleInternalStats)
	s.mux.HandleFunc("POST /internal/cache/flush", s.handleFlushCache)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"node_name":   s.cfg.NodeName,
		"photo_cache": s.cache.HealthAndStats(r.Context()),
		"volumes":     s.vm.ListStats(),
	})
}

func (s *Server) handleGetPhoto(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	volumeID, err := strconv.Atoi(r.PathValue("volume_id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid volume_id")
		return
	}
	cookie, err := strconv.ParseUint(r.PathValue("cookie"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid cookie")
		return
	}
	photoID, err := strconv.ParseUint(r.PathValue("photo_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid photo_id")
		return
	}

	expose := "X-Photo-Cache, X-Store-Node, X-Volume-Id, X-Needle-Offset, X-Lookup-Time-Ms"

	// 1. Check in-memory Redis photo cache first
	if ct, data, status := s.cache.Get(r.Context(), volumeID, cookie, photoID); status == "HIT" {
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Photo-Cache", "HIT")
		w.Header().Set("X-Store-Node", s.cfg.NodeName)
		w.Header().Set("X-Volume-Id", strconv.Itoa(volumeID))
		w.Header().Set("X-Lookup-Time-Ms", fmt.Sprintf("%.2f", elapsedMs))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Access-Control-Expose-Headers", expose)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	} else {
		// 2. Cache MISS or BYPASS -> O(1) positional disk read from `.haystack` volume file
		vol := s.vm.Get(volumeID)
		if vol == nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Volume %d not found", volumeID))
			return
		}

		data, ct, offset, err := vol.Read(photoID, cookie)
		if err != nil {
			switch {
			case errors.Is(err, haystack.ErrNotFound):
				writeError(w, http.StatusNotFound, fmt.Sprintf("Photo %d not found", photoID))
			case errors.Is(err, haystack.ErrInvalidCookie):
				writeError(w, http.StatusForbidden, "Invalid photo cookie")
			default:
				log.Printf("[ERROR] reading photo %d from vol %d: %v", photoID, volumeID, err)
				writeError(w, http.StatusInternalServerError, "Stored object integrity error")
			}
			return
		}

		// 3. Populate Redis photo cache on read miss (read-through caching)
		if status != "BYPASS" {
			s.cache.Set(r.Context(), volumeID, cookie, photoID, ct, data)
		}

		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Photo-Cache", status)
		w.Header().Set("X-Store-Node", s.cfg.NodeName)
		w.Header().Set("X-Volume-Id", strconv.Itoa(volumeID))
		w.Header().Set("X-Needle-Offset", strconv.FormatInt(offset, 10))
		w.Header().Set("X-Lookup-Time-Ms", fmt.Sprintf("%.2f", elapsedMs))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Access-Control-Expose-Headers", expose)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func (s *Server) handleWritePhoto(w http.ResponseWriter, r *http.Request) {
	volumeID, err := strconv.Atoi(r.PathValue("volume_id"))
	if err != nil || volumeID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid volume_id")
		return
	}
	photoID, err := strconv.ParseUint(r.URL.Query().Get("photo_id"), 10, 64)
	if err != nil || photoID == 0 {
		writeError(w, http.StatusBadRequest, "invalid photo_id")
		return
	}
	cookie, err := strconv.ParseUint(r.URL.Query().Get("cookie"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid cookie")
		return
	}
	contentType := r.URL.Query().Get("content_type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, maxWriteBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty photo payload")
		return
	}
	if len(data) > maxWriteBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "photo payload too large")
		return
	}

	vol, err := s.vm.GetOrCreate(volumeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	entry, newFileSize, err := vol.Append(photoID, cookie, data, contentType)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":                 "stored",
		"node_name":              s.cfg.NodeName,
		"volume_id":              volumeID,
		"photo_id":               photoID,
		"cookie":                 cookie,
		"offset":                 entry.Offset,
		"total_needle_bytes":     entry.TotalSize,
		"data_size_bytes":        entry.DataSize,
		"volume_file_size_bytes": newFileSize,
	})
}

func (s *Server) handleDeletePhoto(w http.ResponseWriter, r *http.Request) {
	volumeID, err := strconv.Atoi(r.PathValue("volume_id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid volume_id")
		return
	}
	photoID, err := strconv.ParseUint(r.PathValue("photo_id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid photo_id")
		return
	}

	var cookiePtr *uint64
	if rawCookie := r.URL.Query().Get("cookie"); rawCookie != "" {
		c, parseErr := strconv.ParseUint(rawCookie, 10, 64)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "invalid cookie")
			return
		}
		cookiePtr = &c
	}

	vol := s.vm.Get(volumeID)
	if vol == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Volume %d not found", volumeID))
		return
	}

	entry, err := vol.SoftDelete(photoID, cookiePtr)
	if err != nil {
		switch {
		case errors.Is(err, haystack.ErrNotFound):
			writeError(w, http.StatusNotFound, fmt.Sprintf("Photo %d not found", photoID))
		case errors.Is(err, haystack.ErrInvalidCookie):
			writeError(w, http.StatusForbidden, "Invalid photo cookie")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	// Evict deleted object from Redis photo cache immediately
	s.cache.Delete(r.Context(), volumeID, entry.Cookie, photoID)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":            "deleted",
		"node_name":         s.cfg.NodeName,
		"volume_id":         volumeID,
		"photo_id":          photoID,
		"reclaimable_bytes": entry.TotalSize,
	})
}

func (s *Server) handleCompactVolume(w http.ResponseWriter, r *http.Request) {
	volumeID, err := strconv.Atoi(r.PathValue("volume_id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid volume_id")
		return
	}
	vol := s.vm.Get(volumeID)
	if vol == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Volume %d not found", volumeID))
		return
	}

	res, err := vol.Compact()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res.NodeName = s.cfg.NodeName
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleInternalStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"node_name":   s.cfg.NodeName,
		"photo_cache": s.cache.HealthAndStats(r.Context()),
		"volumes":     s.vm.ListStats(),
	})
}

func (s *Server) handleFlushCache(w http.ResponseWriter, r *http.Request) {
	status := "flushed"
	if err := s.cache.Flush(r.Context()); err != nil {
		status = "error"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    status,
		"node_name": s.cfg.NodeName,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail})
}
