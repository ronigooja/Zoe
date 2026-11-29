package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/internal/memoryapi"
	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

func TestMemoryDrainGapCoalescing(t *testing.T) {
	var state memoryDrainState
	for i := 0; i < 3; i++ {
		if state.result(true, false) {
			t.Fatal("missing worker produced gap")
		}
	}
	if state.result(false, false) {
		t.Fatal("successful drain produced gap")
	}
	if !state.result(true, false) || state.result(true, false) {
		t.Fatal("failure was not coalesced")
	}
	if state.result(false, false) {
		t.Fatal("recovery produced gap")
	}
	if !state.result(false, true) {
		t.Fatal("overflow did not produce gap")
	}
	if !state.result(true, false) {
		t.Fatal("new failure not reported")
	}
}

func TestMemoryObservationPublishesLargeBatchInOrder(t *testing.T) {
	const count = 70
	payload, err := json.Marshal(map[string]string{"text": strings.Repeat("记忆🙂", 3072)})
	if err != nil {
		t.Fatal(err)
	}
	events := make([]memoryapi.Observation, count)
	observedAt := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i := range events {
		kind := "request"
		if i%2 == 1 {
			kind = "response"
		}
		events[i] = memoryapi.Observation{Component: "memory_ingestion", CallID: fmt.Sprintf("%032x", i/2+1), Time: observedAt, Type: kind, Payload: payload, ConversationStart: kind == "request"}
	}
	batch, err := json.Marshal(map[string]any{"events": events, "overflow": false})
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 16384 || len(batch) <= 1024*1024 {
		t.Fatal("fixture does not exceed the former byte ceilings")
	}
	var drained atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/memory/observe" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("invalid observation drain request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if drained.Swap(true) {
			_, _ = w.Write([]byte(`{"events":[],"overflow":false}`))
			return
		}
		_, _ = w.Write(batch)
	}))
	defer server.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("fixture-token"), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := memoryapi.New(server.URL, token, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sub := modelmonitor.Subscribe()
	defer sub.Close()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		runMemoryObservation(stop, client)
	}()
	defer func() { close(stop); <-done }()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for i, want := range events {
		select {
		case item := <-sub.Events:
			got := item.Event
			if item.Gap || got.Truncated || got.Incomplete || got.Component != want.Component || got.CallID != want.CallID || !got.Time.Equal(want.Time) || got.Type != want.Type || got.ConversationStart != want.ConversationStart || !bytes.Equal(got.Payload, want.Payload) {
				t.Fatalf("observation %d was not forwarded in full and in order", i)
			}
		case <-timeout.C:
			t.Fatalf("timed out after %d observations", i)
		}
	}
}
