package split

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type splitProbeDefinition struct {
	TrafficAllocation *int  `json:"trafficAllocation"`
	LastUpdateTime    int64 `json:"lastUpdateTime"`
}

type splitProbePatch struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value int64  `json:"value"`
}

// TestLiveReviewedPatch tests the revision precondition on a disposable flag
// with no consumers. It restores exposure after successful verification.
func TestLiveReviewedPatch(t *testing.T) {
	flag := os.Getenv("SPLIT_REVIEWED_TEST_FLAG")
	if flag == "" {
		t.Skip("set SPLIT_REVIEWED_TEST_FLAG for a disposable flag with no consumers")
	}

	workspace := os.Getenv("SPLIT_REVIEWED_TEST_WORKSPACE")
	environment := os.Getenv("SPLIT_REVIEWED_TEST_ENV")
	token := os.Getenv("SPLIT_TOKEN")
	if !strings.HasPrefix(flag, "rollops-probe-") || workspace == "" || environment == "" || token == "" {
		t.Fatal("require a rollops-probe- flag, its workspace and environment, and Split Admin credentials")
	}

	endpoint := "https://api.split.io/internal/api/v2/splits/ws/" + url.PathEscape(workspace) +
		"/" + url.PathEscape(flag) + "/environments/" + url.PathEscape(environment)
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	checkSplitReviewedPatch(t, client, endpoint, token)
}

func checkSplitReviewedPatch(t *testing.T, client *http.Client, endpoint, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	read := func() (int64, int) {
		t.Helper()
		status, definition, err := splitProbeRequest(ctx, client, endpoint, token, nil)
		if err != nil || status != http.StatusOK || definition.LastUpdateTime <= 0 ||
			definition.TrafficAllocation == nil || *definition.TrafficAllocation < 0 ||
			*definition.TrafficAllocation > 100 {
			t.Fatalf("read disposable flag: HTTP %d, error %v", status, err)
		}
		return definition.LastUpdateTime, *definition.TrafficAllocation
	}

	type writeResult struct {
		status     int
		allocation int
		err        error
	}
	write := func(revision int64, allocation int) writeResult {
		ops := []splitProbePatch{
			{Op: "test", Path: "/lastUpdateTime", Value: revision},
			{Op: "replace", Path: "/trafficAllocation", Value: int64(allocation)},
		}
		status, _, err := splitProbeRequest(ctx, client, endpoint, token, ops)
		return writeResult{status: status, allocation: allocation, err: err}
	}

	revision, allocation := read()
	start := make(chan struct{})
	done := make(chan writeResult, 2)
	for _, next := range []int{(allocation + 1) % 101, (allocation + 2) % 101} {
		go func() {
			<-start
			done <- write(revision, next)
		}()
	}
	close(start)
	a, b := <-done, <-done
	if a.status != http.StatusOK {
		a, b = b, a
	}
	if a.err != nil || b.err != nil || a.status != http.StatusOK || !splitProbeConflict(b.status) {
		t.Fatalf("same revision writes: want one commit and one conflict, got HTTP %d and %d, errors %v and %v",
			a.status, b.status, a.err, b.err)
	}

	committedRevision, committedAllocation := read()
	if committedRevision <= revision || committedAllocation != a.allocation {
		t.Fatal("winning update did not persist its exposure and a new timestamp")
	}
	stale := write(revision, allocation)
	if stale.err != nil || !splitProbeConflict(stale.status) {
		t.Fatalf("stale revision write: HTTP %d, error %v", stale.status, stale.err)
	}
	if currentRevision, currentAllocation := read(); currentRevision != committedRevision ||
		currentAllocation != committedAllocation {
		t.Fatal("stale patch changed the flag definition")
	}

	restored := write(committedRevision, allocation)
	if restored.err != nil || restored.status != http.StatusOK {
		t.Fatalf("restore disposable flag: HTTP %d, error %v", restored.status, restored.err)
	}
	if currentRevision, currentAllocation := read(); currentRevision <= committedRevision ||
		currentAllocation != allocation {
		t.Fatal("restoring exposure did not persist a new revision")
	}
}

func splitProbeConflict(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusConflict || status == http.StatusPreconditionFailed
}

func splitProbeRequest(ctx context.Context, client *http.Client, endpoint, token string, ops []splitProbePatch) (
	int, splitProbeDefinition, error,
) {
	var definition splitProbeDefinition
	method := http.MethodGet
	var body io.Reader
	if len(ops) > 0 {
		payload, err := json.Marshal(ops)
		if err != nil {
			return 0, definition, err
		}
		method = http.MethodPatch
		body = bytes.NewReader(payload)
	}

	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, definition, errors.New("could not construct Split request")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, definition, errors.New("Split request failed")
	}
	defer func() { _ = response.Body.Close() }()

	if method == http.MethodGet && response.StatusCode == http.StatusOK {
		if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&definition); err != nil {
			return response.StatusCode, definition, errors.New("invalid Split flag definition")
		}
	}
	return response.StatusCode, definition, nil
}

func TestReviewedPatchProbe(t *testing.T) {
	var mutex sync.Mutex
	revision, allocation := int64(123), 100
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		if r.Header.Get("Authorization") != "Bearer fixture" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(splitProbeDefinition{TrafficAllocation: &allocation, LastUpdateTime: revision})
		case http.MethodPatch:
			var ops []splitProbePatch
			if err := json.NewDecoder(r.Body).Decode(&ops); err != nil || len(ops) != 2 ||
				ops[0].Op != "test" || ops[0].Path != "/lastUpdateTime" ||
				ops[1].Op != "replace" || ops[1].Path != "/trafficAllocation" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			if ops[0].Value != revision {
				w.WriteHeader(http.StatusConflict)
				return
			}
			allocation = int(ops[1].Value)
			revision++
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	checkSplitReviewedPatch(t, server.Client(), server.URL, "fixture")
}
