package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ronigooja/Zoe/contracts"
	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

func openCodeObservationSocketFixture(t *testing.T) (string, string, func(string, []byte) *httptest.ResponseRecorder) {
	t.Helper()
	s, base, key := clientSocketFixture(t, nil)
	const now = "2026-10-24T12:00:00Z"
	for _, statement := range []string{
		`INSERT INTO actors(id,subject_id,name,status,created_at) VALUES('fixture-device','fixture-owner','test','approved',?)`,
		`INSERT INTO tasks(id,title,goal,source,profile_id,status,version,created_at,updated_at,accepted_at,created_by_device_id,command_id,owner_subject_id) VALUES('fixture-task','title','goal','user','worker','active',1,?1,?1,?1,'fixture-device','fixture-command','fixture-owner')`,
		`INSERT INTO runs(id,task_id,attempt_id,status,desired_control,control_version,fence,runner_id,authorized_device_id,command_id,goal,profile_id,harness,runtime_route_id,model_route_id,role,started_at,runtime_session_id) VALUES('fixture-run','fixture-task','attempt','active','run',1,1,'runner','fixture-device','fixture-command','goal','worker','opencode','runtime','model','worker',?,'session')`,
	} {
		if _, err := s.store.DB().Exec(statement, now); err != nil {
			t.Fatal(err)
		}
	}
	ingress := func(method string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture-credential")
		r.SetPathValue("session_id", "session")
		r = r.WithContext(context.WithValue(r.Context(), runnerPrincipalKey{}, contracts.RunnerPrincipal{RunnerID: "runner", Scopes: []string{"runner:control:read"}}))
		w := httptest.NewRecorder()
		s.handleOpenCodeObservation(w, r)
		return w
	}
	return base, key, ingress
}

func TestOpenCodeObservationMonitorSendsOnlySelectedRequestBody(t *testing.T) {
	base, key, ingress := openCodeObservationSocketFixture(t)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
	if f := readClientSocket(t, c); string(f["type"]) != `"subscribed"` || f["server_request_delta"] != nil {
		t.Fatal("unexpected monitor acknowledgement")
	}
	var in openCodeObservation
	if w := ingress("GET", nil); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &in) != nil || in.Generation == 0 {
		t.Fatal("missing observation lease")
	}
	in.Type, in.ConversationID = "request", strings.Repeat("a", 64)
	repeated := "user:\n旧内容 " + strings.Repeat("x", 1800)
	tail := "Tool result:\n{\"状态\":"
	for i, tc := range []struct {
		text, want string
		truncate   bool
	}{
		{repeated, repeated, false},
		{repeated + "\n\n" + tail, tail, true},
	} {
		in.CallID = strings.Repeat("0", 31) + strconv.Itoa(i+1)
		in.Text, in.Truncated = tc.text, tc.truncate
		setting := strconv.Itoa(i + 1)
		in.RequestSettings = &openCodeRequestSettings{Model: "model-" + setting,
			Tools:   []any{map[string]any{"name": "code_mode_" + setting, "headers": map[string]any{"X-Custom": "private-header"}}},
			Options: map[string]any{"reasoning": map[string]any{"effort": "high"}, "seed": json.Number(setting)}}
		in.RequestSpans = []modelmonitor.RequestSpan{{Role: "user", Start: len("user:\n"), End: len(repeated), Complete: true}}
		if tc.truncate {
			in.RequestSpans = append(in.RequestSpans, modelmonitor.RequestSpan{Role: "tool_result", Start: len(repeated) + len("\n\nTool result:\n"), End: len(tc.text)})
		}
		body, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		if w := ingress("POST", body); w.Code != 204 {
			t.Fatalf("observation %d: %d", i+1, w.Code)
		}
		f := readClientSocket(t, c)
		var e struct {
			modelmonitor.Event
			Delta    json.RawMessage `json:"request_delta"`
			Messages json.RawMessage `json:"request_messages"`
		}
		var payload map[string]json.RawMessage
		if string(f["type"]) != `"event"` || string(f["sequence"]) != strconv.Itoa(i+1) || json.Unmarshal(f["event"], &e) != nil ||
			json.Unmarshal(e.Payload, &payload) != nil || e.Truncated != tc.truncate || len(e.Delta) != 0 || len(e.Messages) != 0 {
			t.Fatalf("unexpected request body for event %d", i+1)
		}
		if text, ok := monitorBodyString(payload["text"]); !ok || text != tc.want || string(payload["model"]) != `"model-`+setting+`"` ||
			string(payload["tools"]) != `[{"headers":"[redacted]","name":"code_mode_`+setting+`"}]` ||
			string(payload["options"]) != `{"reasoning":{"effort":"high"},"seed":`+setting+`}` {
			t.Fatalf("missing or unfiltered request settings for event %d", i+1)
		}
		if tc.truncate {
			want := modelmonitor.RequestSpan{Role: "tool_result", Start: len("Tool result:\n"), End: len(tail)}
			if len(e.RequestSpans) != 1 || e.RequestSpans[0] != want || bytes.Contains(f["event"], []byte("旧内容")) {
				t.Fatal("repeated content leaked or the partial span was not rebased")
			}
		}
	}
}

func TestOpenCodeObservationPathIsExact(t *testing.T) {
	const prefix = "/runner/v1/opencode/sessions/"
	if !isOpenCodeObservationPath(prefix + "session/model-observation") {
		t.Fatal("OpenCode observation must not use the general HTTP body limit")
	}
	for _, path := range []string{prefix + "/model-observation", prefix + "s/extra/model-observation", prefix + "s/model-observation/", "/runner/v1/runs/s/model-observation"} {
		if isOpenCodeObservationPath(path) {
			t.Fatalf("unexpected HTTP body limit exception: %s", path)
		}
	}
}

func TestOpenCodeObservationBindingAndOutput(t *testing.T) {
	s, closeStore := taskEntriesTestServer(t)
	defer closeStore()
	_, err := s.store.DB().Exec(`INSERT INTO runs(id,task_id,attempt_id,status,desired_control,control_version,fence,runner_id,authorized_device_id,command_id,goal,profile_id,harness,runtime_route_id,model_route_id,role,started_at,runtime_session_id) VALUES('entry-run','entries-task','attempt','active','run',1,1,'runner','entries-device','cmd','goal','worker','opencode','runtime','model','worker','2026-10-24T12:00:00Z','session')`)
	if err != nil {
		t.Fatal(err)
	}
	sub := modelmonitor.SubscribeWithOpenCodeContext()
	defer sub.Close()
	request := func(method, session, runner string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/", bytes.NewReader(body))
		r.SetPathValue("session_id", session)
		r = r.WithContext(context.WithValue(r.Context(), runnerPrincipalKey{}, contracts.RunnerPrincipal{RunnerID: runner, Scopes: []string{"runner:control:read"}}))
		w := httptest.NewRecorder()
		s.handleOpenCodeObservation(w, r)
		return w
	}
	w := request("GET", "session", "runner", nil)
	if w.Code != 200 {
		t.Fatalf("GET: %d", w.Code)
	}
	var caps map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &caps); err != nil || string(caps["supports_request_spans"]) != "true" || string(caps["supports_sparse_request_spans"]) != "true" || string(caps["conversation_metadata"]) != "true" || string(caps["supports_fresh_model_conversation"]) != "true" || string(caps["supports_request_settings"]) != "true" || string(caps["supports_context_sources"]) != "true" {
		t.Fatal("GET did not advertise request spans separately")
	}
	var in openCodeObservation
	if err := json.Unmarshal(w.Body.Bytes(), &in); err != nil {
		t.Fatal(err)
	}
	longText := strings.Repeat("界", 20000)
	in.CallID, in.Type, in.Text = strings.Repeat("a", 32), "response", "Bearer supersecret "+longText
	in.Usage = json.RawMessage(`{"input_tokens":12,"details":{"cached_tokens":3}}`)
	post := func() *httptest.ResponseRecorder {
		b, _ := json.Marshal(in)
		return request("POST", "session", "runner", b)
	}
	if code := post().Code; code != 204 {
		t.Fatalf("POST: %d", code)
	}
	select {
	case item := <-sub.Events:
		if item.Event.Component != "opencode_context" || item.Event.Truncated || bytes.Contains(item.Event.Payload, []byte("supersecret")) {
			t.Fatal("invalid output")
		}
		var payload map[string]json.RawMessage
		var text string
		if json.Unmarshal(item.Event.Payload, &payload) != nil || json.Unmarshal(payload["text"], &text) != nil || len(payload) != 2 || text != "[redacted] "+longText || string(payload["usage"]) != string(in.Usage) {
			t.Fatal("invalid payload")
		}
	default:
		t.Fatal("missing output")
	}
	in.Type, in.Text, in.ConversationID = "request", "user:\nBearer fixture-credential", strings.Repeat("b", 64)
	in.RequestMessages = []modelmonitor.RequestMessage{{Role: "user", Text: "Bearer fixture-credential"}}
	for _, incomplete := range []bool{false, true} {
		in.Incomplete = incomplete
		if code := post().Code; code != 204 {
			t.Fatalf("metadata POST: %d", code)
		}
		select {
		case item := <-sub.Events:
			e := item.Event
			if e.ConversationID != in.ConversationID || e.ConversationStart || e.Truncated || e.Incomplete != incomplete {
				t.Fatal("metadata lost or incomplete confused with truncation")
			}
			if incomplete && len(e.RequestMessages) != 0 || !incomplete && (len(e.RequestMessages) != 1 || e.RequestMessages[0].Text != "[redacted]") {
				t.Fatal("messages not filtered or redacted")
			}
		default:
			t.Fatal("missing metadata event")
		}
	}
	in.RequestMessages = nil
	for _, tc := range []struct {
		name, text, wantText string
		end, count           int
		truncated            bool
	}{
		{"verified prefix", "user:\n好\n\nTool result:\n{}", "user:\n好\n\nTool result:\n{}", 9, 1, false},
		{"truncated separator", "user:\n好\n", "user:\n好\n", 9, 1, true},
		{"not UTF-8 boundary", "user:\n好", "user:\n好", 8, 0, false},
		{"server credential filter", "user:\nBearer fixture-credential", "user:\n[redacted]", len("user:\nBearer fixture-credential"), 0, false},
	} {
		in.Text, in.Truncated = tc.text, tc.truncated
		in.RequestSpans = []modelmonitor.RequestSpan{{Role: "user", Start: 6, End: tc.end, Complete: true}}
		if code := post().Code; code != 204 {
			t.Fatalf("%s: POST %d", tc.name, code)
		}
		select {
		case item := <-sub.Events:
			e := item.Event
			var payload map[string]string
			if json.Unmarshal(e.Payload, &payload) != nil || len(payload) != 1 || payload["text"] != tc.wantText || len(e.RequestSpans) != tc.count || e.Truncated != tc.truncated {
				t.Fatalf("%s: payload or spans changed unexpectedly", tc.name)
			}
		default:
			t.Fatalf("%s: missing event", tc.name)
		}
	}
	if code := request("GET", "session", "other", nil).Code; code != 409 {
		t.Fatalf("other runner: %d", code)
	}
	if _, err := s.store.DB().Exec(`UPDATE runs SET runtime_session_id='new-session' WHERE id='entry-run'`); err != nil {
		t.Fatal(err)
	}
	if code := post().Code; code != 409 {
		t.Fatalf("stale session: %d", code)
	}
	if _, err := s.store.DB().Exec(`UPDATE runs SET runtime_session_id='session',fence=2 WHERE id='entry-run'`); err != nil {
		t.Fatal(err)
	}
	if code := post().Code; code != 409 {
		t.Fatalf("stale fence: %d", code)
	}
}

func TestOpenCodeFreshBinding(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforeClaim string
		wantStart   bool
	}{
		{"one-shot", "", true},
		{"auxiliary", "auxiliary", true},
		{"primary before claim", "primary", false},
		{"membership changed", "membership", false},
		{"rotated", "rotation", false},
		{"terminated", "termination", false},
		{"missing authoritative evidence", "unverified", false},
		{"redacted text cannot use offsets", "redacted text", true},
		{"redacted key cannot be published", "redacted key", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, closeStore := taskEntriesTestServer(t)
			defer closeStore()
			_, err := s.store.DB().Exec(`INSERT INTO runs(id,task_id,attempt_id,status,desired_control,control_version,fence,runner_id,authorized_device_id,command_id,goal,profile_id,harness,runtime_route_id,model_route_id,role,started_at) VALUES('entry-run','entries-task','attempt','active','run',1,1,'runner','entries-device','cmd','goal','worker','opencode','runtime','model','worker','2026-10-24T12:00:00Z')`)
			if err != nil {
				t.Fatal(err)
			}
			sub := modelmonitor.SubscribeWithOpenCodeContext()
			defer sub.Close()
			const run, attempt = "entry-run", "attempt"
			record := func(obs contracts.RunnerObservation) {
				t.Helper()
				obs.RunID, obs.AttemptID, obs.Fence, obs.ObservationID = run, attempt, 1, obs.Kind
				r := httptest.NewRequest("POST", "/", bytes.NewReader(raw(obs)))
				r.SetPathValue("run_id", run)
				r.Header.Set("Idempotency-Key", obs.ObservationID)
				r = r.WithContext(context.WithValue(r.Context(), runnerPrincipalKey{}, contracts.RunnerPrincipal{RunnerID: "runner", Scopes: []string{"runner:observe"}}))
				w := httptest.NewRecorder()
				s.handleObservation(w, r)
				if w.Code != 200 {
					t.Fatalf("%s: status %d: %s", obs.Kind, w.Code, w.Body.String())
				}
			}
			post := func(session string, first bool, conversation string) *httptest.ResponseRecorder {
				text := "system:\n始\n環\n\n境"
				key := "core/codemode"
				if tc.beforeClaim == "redacted text" {
					text += " fixture-credential"
				}
				if tc.beforeClaim == "redacted key" {
					key = "core/fixture-credential"
				}
				obs := openCodeObservation{Boot: modelObservationBoot, Generation: modelmonitor.OpenCodeGeneration(), RunID: run, AttemptID: attempt, Fence: 1, CallID: strings.Repeat("a", 32), Type: "request", Text: text, ConversationID: conversation, ConversationStart: true, FirstPrimarySend: first,
					RequestSpans: []modelmonitor.RequestSpan{{Role: "system", Start: 8, End: len(text), Complete: true}},
					ContextSources: []modelmonitor.ContextSource{
						{Start: 8, End: 11, Source: "agent system"},
						{Start: 12, End: len(text), Source: "instructions", Items: []modelmonitor.ContextSourceItem{
							{Start: 12, End: 15, Key: key}, {Start: 17, End: len(text), Key: "core/environment"},
						}},
					},
				}
				r := httptest.NewRequest("POST", "/", bytes.NewReader(raw(obs)))
				r.Header.Set("Authorization", "Bearer fixture-credential")
				r.SetPathValue("session_id", session)
				r = r.WithContext(context.WithValue(r.Context(), runnerPrincipalKey{}, contracts.RunnerPrincipal{RunnerID: "runner", Scopes: []string{"runner:control:read"}}))
				w := httptest.NewRecorder()
				s.handleOpenCodeObservation(w, r)
				return w
			}
			read := func(w *httptest.ResponseRecorder, wantStart bool) {
				t.Helper()
				if w.Code != 204 {
					t.Fatalf("POST: status %d: %s", w.Code, w.Body.String())
				}
				select {
				case item := <-sub.Events:
					if item.Event.ConversationStart != wantStart {
						t.Fatalf("conversation_start: got %v, want %v", item.Event.ConversationStart, wantStart)
					}
					sources := item.Event.ContextSources
					if !wantStart || tc.beforeClaim == "redacted text" {
						if len(sources) != 0 {
							t.Fatal("published provenance without a usable verified start")
						}
					} else {
						if len(sources) != 2 || sources[0].Source != "agent system" || sources[1].Source != "instructions" {
							t.Fatalf("unexpected sources: %#v", sources)
						}
						wantItems := 2
						if tc.beforeClaim == "redacted key" {
							wantItems = 0
						}
						if len(sources[1].Items) != wantItems || bytes.Contains(item.Event.Payload, []byte("context_sources")) || bytes.Contains(raw(item.Event), []byte("fixture-credential")) {
							t.Fatal("provenance changed payload or bypassed filtering")
						}
					}
				case <-time.After(time.Second):
					t.Fatal("missing OpenCode event")
				}
			}
			session, conversation := "session", strings.Repeat("b", 64)
			binding := contracts.RunnerObservation{Kind: "dispatch_bound", RuntimeSessionID: session}
			if tc.beforeClaim != "unverified" {
				binding.Result = raw(map[string]bool{"fresh_model_conversation": true})
			}
			record(binding)
			switch tc.beforeClaim {
			case "auxiliary":
				read(post(session, false, ""), false)
			case "primary":
				read(post(session, false, conversation), false)
			case "membership":
				modelmonitor.Subscribe().Close()
			case "rotation":
				record(contracts.RunnerObservation{Kind: "session_rotated", RuntimeSessionID: "rotated", Result: raw(map[string]string{"old_session_id": session, "new_session_id": "rotated"})})
				if w := post(session, true, conversation); w.Code != 409 {
					t.Fatalf("old session: %d", w.Code)
				}
				session = "rotated"
			case "termination":
				record(contracts.RunnerObservation{Kind: "runtime_terminated", RuntimeSessionID: session, TerminationProof: &contracts.TerminationProof{Source: "runner_host_session", Method: "session_interrupted", RuntimeSessionID: session, CleanupComplete: true, VerifiedAt: time.Now().UTC()}})
				if w := post(session, true, conversation); w.Code != 409 {
					t.Fatalf("terminated session: %d", w.Code)
				}
				return
			}
			read(post(session, true, conversation), tc.wantStart)
			record(binding)
			read(post(session, true, conversation), false)
		})
	}
}

func TestOpenCodeLegacyRequestMessageValidation(t *testing.T) {
	content := strings.Repeat("界", 20000)
	if !matchesOpenCodeText("tool:\n"+content, []modelmonitor.RequestMessage{{Role: "tool", Text: content}}) {
		t.Fatal("complete large message was rejected")
	}
	if matchesOpenCodeText("unknown:\n"+content, []modelmonitor.RequestMessage{{Role: "unknown", Text: content}}) {
		t.Fatal("unknown role was accepted")
	}
}

func TestCleanOpenCodeIncompleteReasons(t *testing.T) {
	input := []string{"opaque_reasoning", "unknown", "opaque_reasoning", "unsupported_structure", "source_unavailable", "previous_context_reference", "attachment_unavailable", "attachment_omitted", "unfinished_content", "attachment_rejected", "unknown"}
	got := cleanOpenCodeIncompleteReasons(input)
	if len(got) != 8 || got[0] != "opaque_reasoning" || got[1] != "unsupported_structure" || got[7] != "attachment_rejected" {
		t.Fatalf("unexpected reasons: %v", got)
	}
}

func TestOpenCodeIncompleteReasonsIngress(t *testing.T) {
	base, key, ingress := openCodeObservationSocketFixture(t)
	c := dialClientSocket(t, base, key, "")
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
	_ = readClientSocket(t, c)
	lease := ingress("GET", nil)
	var caps map[string]json.RawMessage
	var in openCodeObservation
	if json.Unmarshal(lease.Body.Bytes(), &caps) != nil || string(caps["supports_incomplete_reasons"]) != "true" || json.Unmarshal(lease.Body.Bytes(), &in) != nil {
		t.Fatal("missing reasons capability")
	}
	in.CallID, in.Type, in.Text, in.Incomplete = strings.Repeat("a", 32), "request", "x", true
	cases := []struct{ input, want []string }{
		{[]string{"opaque_reasoning", "unsupported_structure"}, []string{"opaque_reasoning", "unsupported_structure"}},
		{[]string{"unknown", "opaque_reasoning", "opaque_reasoning"}, []string{"opaque_reasoning"}},
		{[]string{"source_unavailable", "unsupported_structure", "opaque_reasoning", "previous_context_reference", "attachment_unavailable", "attachment_omitted", "unfinished_content", "attachment_rejected", "future_reason", "opaque_reasoning"}, []string{"source_unavailable", "unsupported_structure", "opaque_reasoning", "previous_context_reference", "attachment_unavailable", "attachment_omitted", "unfinished_content", "attachment_rejected"}},
	}
	for _, tc := range cases {
		in.IncompleteReasons = tc.input
		data, _ := json.Marshal(in)
		if w := ingress("POST", data); w.Code != 204 {
			t.Fatalf("POST: %d", w.Code)
		}
		f := readClientSocket(t, c)
		var event modelmonitor.Event
		if json.Unmarshal(f["event"], &event) != nil || !slices.Equal(event.IncompleteReasons, tc.want) || !event.Incomplete {
			t.Fatal("ingress reasons not preserved and validated")
		}
	}
	in.IncompleteReasons = nil
	in.Text = "[Image attachment]"
	in.Attachments = json.RawMessage(`[{"kind":"image","start":0,"end":18,"data":"invalid"}]`)
	data, _ := json.Marshal(in)
	if w := ingress("POST", data); w.Code != 204 {
		t.Fatalf("attachment POST: %d", w.Code)
	}
	f := readClientSocket(t, c)
	var event modelmonitor.Event
	if json.Unmarshal(f["event"], &event) != nil || !event.Incomplete || !slices.Equal(event.IncompleteReasons, []string{"attachment_rejected"}) {
		t.Fatal("attachment rejection reason missing")
	}
}
