package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"golang.org/x/time/rate"

	"github.com/knarayanareddy/DIGITAL-WILL/internal/action"
	"github.com/knarayanareddy/DIGITAL-WILL/internal/audit"
	"github.com/knarayanareddy/DIGITAL-WILL/internal/crypto"
	"github.com/knarayanareddy/DIGITAL-WILL/internal/health"
	"github.com/knarayanareddy/DIGITAL-WILL/internal/storage"
	"github.com/knarayanareddy/DIGITAL-WILL/internal/will"
)

type tokenContextKey struct{}

type Server struct {
	db            *storage.DB
	willSvc       *will.Service
	actionSvc     *action.Service
	auditSvc      *audit.Service
	health        *health.Service
	crypto        *crypto.Engine
	router        *mux.Router
	limiters      map[string]*rate.Limiter
	limMu         sync.Mutex
	unlockLimiter *rate.Limiter
}

func New(db *storage.DB, willSvc *will.Service, actionSvc *action.Service,
	auditSvc *audit.Service, health *health.Service, crypto *crypto.Engine) *Server {

	s := &Server{
		db:            db,
		willSvc:       willSvc,
		actionSvc:     actionSvc,
		auditSvc:      auditSvc,
		health:        health,
		crypto:        crypto,
		router:        mux.NewRouter(),
		limiters:      make(map[string]*rate.Limiter),
		unlockLimiter: rate.NewLimiter(rate.Every(time.Second), 5),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.router.Use(s.loggingMiddleware, s.securityHeaders, s.loopbackOnly)

	api := s.router.PathPrefix("/api/v1").Subrouter()

	// Public routes (before auth)
	api.HandleFunc("/health", s.handleHealth).Methods("GET")
	api.HandleFunc("/unlock", s.handleUnlock).Methods("POST")

	// Auth required
	api.Use(s.authMiddleware)

	api.HandleFunc("/status", s.handleStatus).Methods("GET")
	api.HandleFunc("/wills", s.handleListWills).Methods("GET")
	api.HandleFunc("/wills", s.handleCreateWill).Methods("POST")
	api.HandleFunc("/wills/{id}", s.handleGetWill).Methods("GET")
	api.HandleFunc("/wills/{id}", s.handleUpdateWill).Methods("PUT")
	api.HandleFunc("/wills/{id}", s.handleArchiveWill).Methods("DELETE")
	api.HandleFunc("/wills/{id}/activate", s.handleActivateWill).Methods("POST")
	api.HandleFunc("/wills/{id}/pause", s.handlePauseWill).Methods("POST")
	api.HandleFunc("/wills/{id}/checkin", s.handleCheckinWill).Methods("POST")
	api.HandleFunc("/checkin", s.handleCheckinAll).Methods("POST")
	api.HandleFunc("/wills/{id}/actions", s.handleListActions).Methods("GET")
	api.HandleFunc("/wills/{id}/actions", s.handleAddAction).Methods("POST")
	api.HandleFunc("/wills/{id}/actions/{aid}", s.handleUpdateAction).Methods("PUT")
	api.HandleFunc("/wills/{id}/actions/{aid}", s.handleDeleteAction).Methods("DELETE")
	api.HandleFunc("/audit", s.handleListAudit).Methods("GET")
	api.HandleFunc("/audit/{id}", s.handleGetAuditEvent).Methods("GET")
	api.HandleFunc("/tokens", s.handleCreateToken).Methods("POST")
	api.HandleFunc("/tokens/{id}", s.handleRevokeToken).Methods("DELETE")
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(b []byte) (int, error) {
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	return sw.ResponseWriter.Write(b)
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := uuid.New().String()
		w.Header().Set("X-Request-ID", reqID)
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(sw, r)

		slog.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"latency_ms", time.Since(start).Milliseconds(),
			"request_id", reqID,
		)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = strings.Trim(r.RemoteAddr, "[]")
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			s.writeError(w, http.StatusForbidden, "FORBIDDEN", "loopback only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			s.writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing bearer token")
			return
		}
		token := strings.TrimPrefix(auth, "Bearer ")
		if token == "" {
			s.writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid token")
			return
		}
		tokenHash := s.crypto.HashToken(token)

		// Verify the token before creating a limiter entry so arbitrary
		// bearer strings cannot grow the limiter map without bound.
		var count int
		now := time.Now().Unix()
		err := s.db.QueryRow(`
			SELECT COUNT(*) FROM tokens 
			WHERE token_hash = ? AND (expires_at IS NULL OR expires_at > ?)
		`, tokenHash, now).Scan(&count)
		if err != nil || count == 0 {
			s.writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid token")
			return
		}

		lim := s.getLimiter(tokenHash)
		if !lim.Allow() {
			s.writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "too many requests")
			return
		}

		_, _ = s.db.Exec(`UPDATE tokens SET last_used = ? WHERE token_hash = ?`, now, tokenHash)

		ctx := context.WithValue(r.Context(), tokenContextKey{}, tokenHash)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) getLimiter(tokenHash string) *rate.Limiter {
	s.limMu.Lock()
	defer s.limMu.Unlock()

	if lim, ok := s.limiters[tokenHash]; ok {
		return lim
	}
	if len(s.limiters) >= 1024 {
		for k := range s.limiters {
			delete(s.limiters, k)
			if len(s.limiters) < 512 {
				break
			}
		}
	}
	lim := rate.NewLimiter(rate.Every(time.Minute), 60)
	s.limiters[tokenHash] = lim
	return lim
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) writeError(w http.ResponseWriter, status int, code, message string) {
	reqID := w.Header().Get("X-Request-ID")
	s.writeJSON(w, status, map[string]interface{}{
		"error": map[string]string{
			"code":       code,
			"message":    message,
			"request_id": reqID,
		},
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	st := s.health.Check()
	s.writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleUnlock(w http.ResponseWriter, r *http.Request) {
	if s.crypto.IsInitialized() {
		s.writeJSON(w, http.StatusOK, map[string]string{"status": "already_unlocked"})
		return
	}
	if !s.unlockLimiter.Allow() {
		s.writeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "too many unlock attempts")
		return
	}

	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid json")
		return
	}

	// Load crypto meta
	var meta crypto.CryptoMeta
	err := s.db.QueryRow(`
		SELECT id, kek_id, dek_ciphertext, dek_nonce, pbkdf2_salt, pbkdf2_iters, created_at
		FROM crypto_meta LIMIT 1
	`).Scan(&meta.ID, &meta.KEKID, &meta.DEKCiphertext, &meta.DEKNonce, &meta.PBKDF2Salt, &meta.PBKDF2Iters, &meta.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.writeError(w, http.StatusBadRequest, "NOT_CONFIGURED", "no crypto meta; initialize with the CLI first")
			return
		}
		slog.Error("failed to load crypto meta", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load crypto metadata")
		return
	}

	if err := s.crypto.Initialize(req.Passphrase, &meta); err != nil {
		s.auditSvc.Log(audit.EventCheckInFailed, "unlock", nil, map[string]interface{}{"error": err.Error()})
		s.writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "invalid passphrase")
		return
	}

	// Verify by decrypting DEK
	if _, err := s.crypto.DecryptDEK(&meta); err != nil {
		s.writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "decryption failed")
		return
	}

	s.auditSvc.Log(audit.EventUnlock, "user", nil, nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "unlocked"})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleListWills(w http.ResponseWriter, r *http.Request) {
	wills, err := s.willSvc.List()
	if err != nil {
		slog.Error("failed to list wills", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list wills")
		return
	}
	s.writeJSON(w, http.StatusOK, wills)
}

func (s *Server) handleCreateWill(w http.ResponseWriter, r *http.Request) {
	if !s.crypto.IsInitialized() {
		s.writeError(w, http.StatusForbidden, "FORBIDDEN", "crypto not initialized")
		return
	}

	var req struct {
		Name               string `json:"name"`
		CheckInIntervalSec int    `json:"check_in_interval_sec"`
		Content            string `json:"content"`
		CryptoMetaID       string `json:"crypto_meta_id"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid json")
		return
	}

	if req.Name == "" || req.CheckInIntervalSec <= 0 || req.CryptoMetaID == "" {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "name, interval and crypto_meta_id required")
		return
	}

	// Load full crypto meta row (critical for DEK decryption)
	var cmeta crypto.CryptoMeta
	err := s.db.QueryRow(`
		SELECT id, kek_id, dek_ciphertext, dek_nonce, pbkdf2_salt, pbkdf2_iters, created_at
		FROM crypto_meta WHERE id = ?
	`, req.CryptoMetaID).Scan(&cmeta.ID, &cmeta.KEKID, &cmeta.DEKCiphertext, &cmeta.DEKNonce,
		&cmeta.PBKDF2Salt, &cmeta.PBKDF2Iters, &cmeta.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "crypto meta not found")
			return
		}
		slog.Error("failed to load crypto meta", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load crypto metadata")
		return
	}

	dek, err := s.crypto.DecryptDEK(&cmeta)
	if err != nil {
		slog.Error("failed to decrypt DEK", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to get DEK")
		return
	}

	created, err := s.willSvc.Create(req.Name, req.CheckInIntervalSec, req.Content, req.CryptoMetaID, dek)
	if err != nil {
		slog.Error("failed to create will", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create will")
		return
	}

	s.writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleGetWill(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	will, err := s.willSvc.Get(id)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "NOT_FOUND", "will not found")
		return
	}
	s.writeJSON(w, http.StatusOK, will)
}

func (s *Server) handleUpdateWill(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "name required")
		return
	}

	now := time.Now().Unix()
	res, err := s.db.Exec(`UPDATE wills SET name = ?, updated_at = ? WHERE id = ?`, req.Name, now, id)
	if err != nil {
		slog.Error("failed to update will", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to update will")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		s.writeError(w, http.StatusNotFound, "NOT_FOUND", "will not found")
		return
	}
	s.auditSvc.Log(audit.EventConfigChanged, "user", &id, map[string]interface{}{"field": "name"})
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *Server) handleArchiveWill(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if err := s.willSvc.Archive(id); err != nil {
		slog.Error("failed to archive will", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to archive will")
		return
	}
	s.auditSvc.Log(audit.EventWillArchived, "user", &id, nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "archived"})
}

func (s *Server) handleActivateWill(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	now := time.Now().Unix()
	var interval int
	err := s.db.QueryRow(`SELECT check_in_interval_sec FROM wills WHERE id = ? AND status = 'DRAFT'`, id).Scan(&interval)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.writeError(w, http.StatusNotFound, "NOT_FOUND", "draft will not found")
			return
		}
		slog.Error("failed to load draft will", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to activate will")
		return
	}
	if interval <= 0 {
		s.writeError(w, http.StatusBadRequest, "INVALID_STATE", "will has invalid check-in interval")
		return
	}
	res, err := s.db.Exec(`
		UPDATE wills 
		SET status = 'ACTIVE', next_check_in_deadline = ?, updated_at = ?
		WHERE id = ? AND status = 'DRAFT'
	`, now+int64(interval), now, id)
	if err != nil {
		slog.Error("failed to activate will", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to activate will")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		s.writeError(w, http.StatusConflict, "INVALID_TRANSITION", "will is no longer a draft")
		return
	}
	s.auditSvc.Log(audit.EventWillActivated, "user", &id, nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "activated"})
}

func (s *Server) handlePauseWill(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if err := s.willSvc.Transition(id, "ACTIVE", "PAUSED"); err != nil {
		s.writeError(w, http.StatusBadRequest, "INVALID_TRANSITION", err.Error())
		return
	}
	s.auditSvc.Log(audit.EventWillPaused, "user", &id, nil)
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "paused"})
}

func (s *Server) handleCheckinWill(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if err := s.willSvc.CheckIn(id); err != nil {
		s.writeError(w, http.StatusBadRequest, "CHECKIN_FAILED", err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "checked_in"})
}

func (s *Server) handleCheckinAll(w http.ResponseWriter, r *http.Request) {
	wills, err := s.willSvc.List()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list wills")
		return
	}
	checkedIn := 0
	for _, item := range wills {
		if item.Status != "ACTIVE" {
			continue
		}
		if err := s.willSvc.CheckIn(item.ID); err == nil {
			checkedIn++
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "checked_in": checkedIn})
}

func (s *Server) handleListActions(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	actions, err := s.actionSvc.ListByWill(id)
	if err != nil {
		slog.Error("failed to list actions", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list actions")
		return
	}
	s.writeJSON(w, http.StatusOK, actions)
}

func (s *Server) handleAddAction(w http.ResponseWriter, r *http.Request) {
	if !s.crypto.IsInitialized() {
		s.writeError(w, http.StatusForbidden, "FORBIDDEN", "crypto not initialized")
		return
	}

	id := mux.Vars(r)["id"]
	var req struct {
		Type     string          `json:"type"`
		Position int             `json:"position"`
		Config   json.RawMessage `json:"config"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid json")
		return
	}

	var cfg action.Config
	if len(req.Config) == 0 || json.Unmarshal(req.Config, &cfg) != nil {
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid action config")
		return
	}

	// Get crypto meta
	var metaID string
	if err := s.db.QueryRow("SELECT id FROM crypto_meta LIMIT 1").Scan(&metaID); err != nil {
		s.writeError(w, http.StatusBadRequest, "NOT_CONFIGURED", "crypto metadata not found")
		return
	}

	// Load full crypto meta row
	var cmeta crypto.CryptoMeta
	err := s.db.QueryRow(`
		SELECT id, kek_id, dek_ciphertext, dek_nonce, pbkdf2_salt, pbkdf2_iters, created_at
		FROM crypto_meta WHERE id = ?
	`, metaID).Scan(&cmeta.ID, &cmeta.KEKID, &cmeta.DEKCiphertext, &cmeta.DEKNonce,
		&cmeta.PBKDF2Salt, &cmeta.PBKDF2Iters, &cmeta.CreatedAt)
	if err != nil {
		slog.Error("failed to load crypto meta", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load crypto metadata")
		return
	}

	dek, err := s.crypto.DecryptDEK(&cmeta)
	if err != nil {
		slog.Error("failed to decrypt DEK", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decrypt key material")
		return
	}

	a, err := s.actionSvc.Create(id, action.Type(req.Type), req.Position, &cfg, metaID, dek)
	if err != nil {
		slog.Error("failed to create action", "error", err)
		s.writeError(w, http.StatusBadRequest, "BAD_REQUEST", "failed to create action")
		return
	}
	s.writeJSON(w, http.StatusCreated, a)
}

func (s *Server) handleUpdateAction(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "not_implemented_yet"})
}

func (s *Server) handleDeleteAction(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "not_implemented_yet"})
}

func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(`
		SELECT id, timestamp, event_type, will_id, actor, metadata, checksum 
		FROM audit_log ORDER BY seq DESC LIMIT 100
	`)
	if err != nil {
		slog.Error("failed to query audit log", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to read audit log")
		return
	}
	defer rows.Close()

	var events []map[string]interface{}
	for rows.Next() {
		var id, et, actor, meta, checksum string
		var ts int64
		var willID sql.NullString
		if err := rows.Scan(&id, &ts, &et, &willID, &actor, &meta, &checksum); err != nil {
			slog.Error("failed to scan audit row", "error", err)
			s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to read audit log")
			return
		}
		events = append(events, map[string]interface{}{
			"id": id, "timestamp": ts, "event_type": et, "will_id": willID.String, "actor": actor,
			"metadata": meta, "checksum": checksum,
		})
	}
	if err := rows.Err(); err != nil {
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to read audit log")
		return
	}
	s.writeJSON(w, http.StatusOK, events)
}

func (s *Server) handleGetAuditEvent(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	token, err := s.crypto.GenerateToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to generate token")
		return
	}
	hash := s.crypto.HashToken(token)
	now := time.Now().Unix()
	id := uuid.New().String()

	_, err = s.db.Exec(`
		INSERT INTO tokens (id, token_hash, created_at) VALUES (?, ?, ?)
	`, id, hash, now)
	if err != nil {
		slog.Error("failed to create token", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create token")
		return
	}

	s.writeJSON(w, http.StatusCreated, map[string]string{"id": id, "token": token})
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	res, err := s.db.Exec(`DELETE FROM tokens WHERE id = ?`, id)
	if err != nil {
		slog.Error("failed to revoke token", "error", err)
		s.writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to revoke token")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		s.writeError(w, http.StatusNotFound, "NOT_FOUND", "token not found")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}
