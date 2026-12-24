package handler_test

// These tests run the whole path, from an HTTP request through Redis and a
// worker to a container and back. They need Docker and Redis, and are skipped
// unless CEE_LIVE=1. They empty the job queue, so use a throwaway Redis.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/garv2003/code-execution-engine/internal/config"
	"github.com/garv2003/code-execution-engine/internal/handler"
	"github.com/garv2003/code-execution-engine/internal/models"
	"github.com/garv2003/code-execution-engine/internal/pushsub"
	"github.com/garv2003/code-execution-engine/internal/sandbox"
	"github.com/garv2003/code-execution-engine/internal/worker"
)

func liveAPI(t *testing.T, workers, maxQueued int) *httptest.Server {
	t.Helper()
	if os.Getenv("CEE_LIVE") != "1" {
		t.Skip("set CEE_LIVE=1 to run against Docker and Redis")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := pushsub.NewRedisClient(cfg.RedisURL)
	if err != nil {
		t.Fatal(err)
	}
	for {
		if n, err := rc.JobQueueLength(context.Background()); err != nil {
			t.Fatal(err)
		} else if n == 0 {
			break
		}
		_, _ = rc.PopJob(context.Background())
	}
	langs, err := sandbox.LoadLanguageConfig("../../languages.json")
	if err != nil {
		t.Fatal(err)
	}
	if workers > 0 {
		sb, err := sandbox.NewDockerSandbox(cfg, langs)
		if err != nil {
			t.Fatal(err)
		}
		pool := worker.NewWorkerPool(rc, sb, nil, workers)
		pool.Start()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := pool.Stop(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	submit := handler.NewSubmitHandler(rc, nil, langs, maxQueued, 5*time.Second)
	result := handler.NewResultHandler(rc)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /submit", submit.Submit)
	mux.HandleFunc("GET /result/{id}", result.Result)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func submit(t *testing.T, srv *httptest.Server, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/submit", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out.ID
}

func getResult(t *testing.T, srv *httptest.Server, id string) (int, models.ExecutionResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/result/"+id, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("stream ended with %v after %q", err, body)
	}
	events := strings.Split(strings.TrimSpace(string(body)), "\n\n")
	var res models.ExecutionResult
	_ = json.Unmarshal([]byte(strings.TrimPrefix(events[len(events)-1], "data: ")), &res)
	return resp.StatusCode, res
}

func TestLiveSubmitAndStreamResults(t *testing.T) {
	srv := liveAPI(t, 2, 100)
	var ids []string
	for i := 0; i < 4; i++ {
		code, id := submit(t, srv, `{"language":"python","code":"print(input())","stdin":"hello"}`)
		if code != http.StatusAccepted {
			t.Fatalf("submit: status %d", code)
		}
		ids = append(ids, id)
	}
	for _, id := range ids {
		for _, when := range []string{"live", "cached"} {
			if _, res := getResult(t, srv, id); res.ID != id || res.Stdout != "hello\n" {
				t.Errorf("%s result for %s: %+v", when, id, res)
			}
		}
	}
}

func TestLiveUnknownJobIsNotFound(t *testing.T) {
	srv := liveAPI(t, 0, 100)
	if code, _ := getResult(t, srv, "no-such-job"); code != http.StatusNotFound {
		t.Errorf("status %d, want 404", code)
	}
}

func TestLiveFullQueueTurnsWorkAway(t *testing.T) {
	srv := liveAPI(t, 0, 2)
	want := []int{202, 202, 429}
	for i, w := range want {
		if code, _ := submit(t, srv, `{"language":"python","code":"print(1)"}`); code != w {
			t.Errorf("submission %d: status %d, want %d", i+1, code, w)
		}
	}
}

func TestLiveOversizedSubmission(t *testing.T) {
	srv := liveAPI(t, 0, 2)
	if code, _ := submit(t, srv, `{"language":"python","code":"`+strings.Repeat("x", 2<<20)+`"}`); code != 413 {
		t.Errorf("status %d, want 413", code)
	}
}

func TestLiveFileNamesStayInsideTheJob(t *testing.T) {
	srv := liveAPI(t, 0, 10)
	for _, name := range []string{"../escape", "/etc/passwd", "a/../../b", `..\\escape`} {
		if code, _ := submit(t, srv, `{"language":"python","files":{"`+name+`":"x"}}`); code != 400 {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
	if code, _ := submit(t, srv, `{"language":"python","files":{"dir/data.txt":"x"}}`); code != 202 {
		t.Errorf("a normal nested name was refused: status %d", code)
	}
}
