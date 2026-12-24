package handler

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/garv2003/code-execution-engine/internal/db"
	"github.com/garv2003/code-execution-engine/internal/models"
	"github.com/garv2003/code-execution-engine/internal/pushsub"
	"github.com/garv2003/code-execution-engine/internal/sandbox"
)

type SubmitHandler struct {
	redisClient *pushsub.RedisClient
	pgDB        *db.PostgresDB
	languages   map[string]sandbox.LanguageSpec
	maxQueued   int
	// defaultTimeout applies to languages without a limit of their own.
	defaultTimeout time.Duration
}

// maxRequestBytes bounds a submission, which is stored in Redis while queued.
const maxRequestBytes = 1 << 20

func NewSubmitHandler(rc *pushsub.RedisClient, pgDB *db.PostgresDB, languages map[string]sandbox.LanguageSpec, maxQueued int, defaultTimeout time.Duration) SubmitHandler {
	return SubmitHandler{
		redisClient:    rc,
		pgDB:           pgDB,
		languages:      languages,
		maxQueued:      maxQueued,
		defaultTimeout: defaultTimeout,
	}
}

type submitRequest struct {
	Language  string            `json:"language"`
	Code      string            `json:"code"`
	Files     map[string]string `json:"files"`
	Stdin     string            `json:"stdin"`
	TimeoutMS int               `json:"timeout_ms"`
}

func (sh *SubmitHandler) Submit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req submitRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"Submission is too large"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"Invalid request payload"}`))
		return
	}

	if req.Language == "" || (req.Code == "" && len(req.Files) == 0) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"language and code or files are required fields"}`))
		return
	}

	spec, exists := sh.languages[req.Language]
	if !exists {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"Unsupported language"}`))
		return
	}

	for name := range req.Files {
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\\x00") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"file names must be relative paths inside the job directory"}`))
			return
		}
	}

	limit := sh.defaultTimeout
	if spec.TimeoutMS > 0 {
		limit = time.Duration(spec.TimeoutMS) * time.Millisecond
	}
	timeout := limit
	if requested := time.Duration(req.TimeoutMS) * time.Millisecond; requested > 0 {
		timeout = min(requested, limit)
	}

	// Turn work away while the queue is full instead of accepting jobs that
	// would wait too long. Concurrent requests can overshoot slightly.
	if queued, err := sh.redisClient.JobQueueLength(r.Context()); err == nil && queued >= int64(sh.maxQueued) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"Queue is full, try again shortly"}`))
		return
	}

	jobID := generateUUID()
	job := &models.Job{
		ID:            jobID,
		Language:      req.Language,
		Code:          req.Code,
		Files:         req.Files,
		Stdin:         req.Stdin,
		Timeout:       timeout,
		MemoryLimitMB: spec.MemoryMB,
	}

	record := &models.JobRecord{
		ID:            jobID,
		Language:      req.Language,
		Status:        models.JobStatusQueued,
		TimeoutMS:     int64(timeout / time.Millisecond),
		MemoryLimitMB: spec.MemoryMB,
		CreatedAt:     time.Now().UTC(),
	}

	if err := sh.redisClient.StoreJobRecord(r.Context(), record); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"error":"Failed to store job: %s"}`, err.Error())
		return
	}

	if sh.pgDB != nil {
		if err := sh.pgDB.UpsertJobRecord(r.Context(), record); err != nil {
			slog.Warn("Failed to save job history", "job_id", jobID, "error", err)
		}
	}

	if err := sh.redisClient.PushJob(r.Context(), job); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"error":"Failed to queue job: %s"}`, err.Error())
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = fmt.Fprintf(w, `{"id":"%s","status":"queued"}`, jobID)
}

func generateUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
