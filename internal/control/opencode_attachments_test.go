package control

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

func TestOpenCodeObservationAttachmentWire(t *testing.T) {
	base, key, ingress := openCodeObservationSocketFixture(t)
	c := dialClientSocket(t, base, key, "")
	c.SetReadLimit(4096)
	writeClientSocket(t, c, `{"channel":"model_monitor","type":"subscribe","subscription_id":"sub","include_opencode_context":true}`)
	if f := readClientSocket(t, c); string(f["type"]) != `"subscribed"` {
		t.Fatal("missing monitor acknowledgement")
	}
	var in openCodeObservation
	var caps struct {
		SupportsAttachments bool `json:"supports_attachments"`
	}
	if w := ingress("GET", nil); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &in) != nil || in.Generation == 0 ||
		json.Unmarshal(w.Body.Bytes(), &caps) != nil || !caps.SupportsAttachments {
		t.Fatal("missing observation lease or attachment capability")
	}
	const prefix = "user:\n前文"
	const suffix = "\n\nassistant:\n後文"
	const marker = "[Image attachment]"
	imageText := prefix + "\n\n" + marker + suffix
	image := openCodeAttachment{Kind: "image", Start: len(prefix + "\n\n"), End: len(prefix + "\n\n" + marker), MediaType: "image/png", Data: "AAE="}
	changed := image
	changed.Data = "AgM="
	large := openCodeAttachment{Kind: "audio", Start: 0, End: len("[Audio attachment]"), MediaType: "audio/wav",
		Data: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0, 1, 127, 255}, 2048))}
	file := openCodeAttachment{Kind: "file", Start: 0, End: len("[File attachment]"), Reference: "files/provider-id", Filename: "brief.txt"}
	literal := prefix + " (quote: " + marker + ")"
	in.ConversationID = strings.Repeat("a", 64)
	in.RequestSettings = &openCodeRequestSettings{Tools: []any{map[string]any{"name": "tool"}}}
	for i, tc := range []struct {
		kind, text, wantedText  string
		attachments             []openCodeAttachment
		chunked, tools, invalid bool
	}{
		{"request", prefix, prefix, nil, false, true, false},
		{"request", imageText, imageText, []openCodeAttachment{image}, false, false, false},
		{"request", imageText, imageText, []openCodeAttachment{changed}, false, false, false},
		{"request", imageText, imageText, []openCodeAttachment{changed}, false, false, false},
		{"request", prefix + suffix, prefix + suffix, nil, false, false, false}, // attachment removed; no prior text baseline
		{"request", imageText, imageText, nil, false, false, true},
		{"request", prefix + suffix, prefix + suffix, nil, false, false, false}, // invalid marker did not establish a baseline
		{"request", literal, literal, nil, false, false, false},
		{"request", literal + suffix, literal + suffix, nil, false, false, false}, // literal marker does not establish a baseline
		{"request", prefix + suffix, prefix + suffix, nil, false, false, false},
		{"request", prefix + suffix, "", nil, false, false, false}, // attachment-free text comparison still works
		{"response", "[File attachment]", "[File attachment]", []openCodeAttachment{file}, false, false, false},
		{"response", "[Audio attachment]", "[Audio attachment]", []openCodeAttachment{large}, true, false, false},
	} {
		in.Type, in.Text, in.CallID = tc.kind, tc.text, fmt.Sprintf("%032x", i+1)
		in.Attachments, in.RequestSpans = nil, nil
		if tc.attachments != nil {
			in.Attachments = raw(tc.attachments)
		}
		if tc.invalid {
			bad := image
			bad.Data = "invalid"
			in.Attachments = raw([]openCodeAttachment{bad})
		}
		if strings.HasPrefix(tc.text, prefix) {
			end := len(prefix)
			if strings.HasPrefix(tc.text, literal) {
				end = len(literal)
			}
			in.RequestSpans = []modelmonitor.RequestSpan{{Role: "user", Start: len("user:\n"), End: end, Complete: true}}
			if strings.HasSuffix(tc.text, suffix) {
				in.RequestSpans = append(in.RequestSpans, modelmonitor.RequestSpan{Role: "assistant", Start: len(tc.text) - len("後文"), End: len(tc.text), Complete: true})
			}
		}
		if w := ingress("POST", raw(in)); w.Code != 204 {
			t.Fatalf("step %d: POST %d", i, w.Code)
		}
		f := readClientSocket(t, c)
		if tc.chunked {
			var joined []byte
			for chunks := 1; ; chunks++ {
				var segment []byte
				if string(f["type"]) != `"event_chunk"` || string(f["channel"]) != `"model_monitor"` || string(f["subscription_id"]) != `"sub"` ||
					json.Unmarshal(f["data"], &segment) != nil || len(segment) == 0 {
					t.Fatal("invalid attachment chunk")
				}
				joined = append(joined, segment...)
				if string(f["final"]) == "true" {
					f = nil
					if chunks < 2 || json.Unmarshal(joined, &f) != nil {
						t.Fatal("attachment chunks did not reconstruct an event")
					}
					break
				}
				if string(f["final"]) != "false" {
					t.Fatal("invalid chunk final flag")
				}
				f = readClientSocket(t, c)
			}
		}
		var e struct {
			modelmonitor.Event
			AttachmentMetadata json.RawMessage `json:"attachments"`
		}
		var p struct {
			Text        string               `json:"text"`
			Attachments []openCodeAttachment `json:"attachments"`
			Tools       json.RawMessage      `json:"tools"`
		}
		if string(f["type"]) != `"event"` || string(f["sequence"]) != fmt.Sprint(i+1) || json.Unmarshal(f["event"], &e) != nil ||
			json.Unmarshal(e.Payload, &p) != nil || e.Incomplete != tc.invalid || e.Truncated || p.Text != tc.wantedText ||
			!slices.Equal(p.Attachments, tc.attachments) || tc.tools != (p.Tools != nil) || e.AttachmentMetadata != nil ||
			(strings.Contains(tc.text, marker) && !slices.Equal(e.RequestSpans, in.RequestSpans)) {
			t.Fatalf("step %d: wrong attachment, text, flags, or tool comparison", i)
		}
	}

	t.Run("server filtering preserves valid text", func(t *testing.T) {
		in.Type, in.Text = "response", "fixture-credential\n\n"+marker
		start := len("fixture-credential\n\n")
		in.Attachments = raw([]openCodeAttachment{{Kind: "image", Start: start, End: len(in.Text), Data: "AA=="}})
		if w := ingress("POST", raw(in)); w.Code != 204 {
			t.Fatalf("POST: %d", w.Code)
		}
		var e modelmonitor.Event
		if f := readClientSocket(t, c); json.Unmarshal(f["event"], &e) != nil || !e.Incomplete || e.Truncated ||
			!bytes.Equal(e.Payload, monitorTextBody("[redacted]\n\n"+marker)) {
			t.Fatal("filtered text and attachment metadata did not separate")
		}
	})
}

func TestCleanOpenCodeAttachments(t *testing.T) {
	const marker = "[Image attachment]"
	const secret = "known-fixture-secret"
	const image = `{"start":0,"end":18,"kind":"image","data":"AA=="}`
	for _, tc := range []struct {
		name, entries, text string
		spans               []modelmonitor.RequestSpan
		count               int
		complete            bool
	}{
		{"proper range and padded bytes", "[" + image + "]", marker, nil, 1, true},
		{"empty array", `[]`, marker, nil, 0, true},
		{"malformed array", `{}`, marker, nil, 0, false},
		{"null array", `null`, marker, nil, 0, false},
		{"noncanonical pad bits", strings.Replace(image, "AA==", "AB==", 1), marker, nil, 0, false},
		{"unpadded", strings.Replace(image, "AA==", "AA", 1), marker, nil, 0, false},
		{"newline", strings.Replace(image, "AA==", `AA==\n`, 1), marker, nil, 0, false},
		{"decoded exact secret", strings.Replace(image, "AA==", base64.StdEncoding.EncodeToString([]byte("x"+secret+"x")), 1), marker, nil, 0, false},
		{"raw bytes not regex scrubbed", "[" + strings.Replace(image, "AA==", base64.StdEncoding.EncodeToString([]byte("Bearer arbitrary")), 1) + "]", marker, nil, 1, true},
		{"both data and reference", strings.Replace(image, `"data"`, `"reference":"file-x","data"`, 1), marker, nil, 0, false},
		{"null data with reference", strings.Replace(image, `"data":"AA=="`, `"data":null,"reference":"file-x"`, 1), marker, nil, 0, false},
		{"non-string filename", strings.Replace(image, `"data"`, `"filename":null,"data"`, 1), marker, nil, 0, false},
		{"unknown field", strings.Replace(image, `"data"`, `"url":"https://example.com","data"`, 1), marker, nil, 0, false},
		{"wrong start type", strings.Replace(image, `"start":0`, `"start":"0"`, 1), marker, nil, 0, false},
		{"not a standalone block", "[" + image + "]", marker + " suffix", nil, 0, false},
		{"not the matching kind", strings.Replace(image, `"image"`, `"audio"`, 1), marker, nil, 0, false},
		{"indexed marker", "[" + image + "]", marker, []modelmonitor.RequestSpan{{Start: 0, End: len(marker)}}, 0, false},
		{"duplicate association", "[" + image + "," + image + "]", marker, nil, 0, false},
		{"partially invalid array", "[" + image + `, false]`, marker, nil, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := tc.entries
			if strings.HasPrefix(entries, `{"start"`) {
				entries = "[" + entries + "]"
			}
			got, complete := cleanOpenCodeAttachments(json.RawMessage(entries), tc.text, false, tc.spans, []string{secret})
			if len(got) != tc.count || complete != tc.complete {
				t.Fatalf("got %d retained, complete=%v", len(got), complete)
			}
		})
	}
	const pair = marker + "\n\n[File attachment]"
	ordered, complete := cleanOpenCodeAttachments(raw([]openCodeAttachment{
		{Kind: "file", Start: len(marker + "\n\n"), End: len(pair), Reference: "file-x"},
		{Kind: "image", Start: 0, End: len(marker), Data: "AA=="},
	}), pair, false, nil, nil)
	if !complete || len(ordered) != 2 || ordered[0].Kind != "image" || ordered[1].Kind != "file" {
		t.Fatal("valid attachments were not delivered in text order")
	}
	input := []openCodeAttachment{{Kind: "image", Start: 0, End: len(marker), MediaType: "image/png", Filename: "Bearer unknown-token",
		Reference: "https://user:pass@example.com/image.png?token=" + secret + "#fragment"}}
	got, complete := cleanOpenCodeAttachments(raw(input), marker, false, nil, []string{secret})
	if !complete || len(got) != 1 || got[0].Reference != "https://example.com/image.png" || got[0].Filename != "[redacted]" || got[0].MediaType != "image/png" {
		t.Fatal("reference credentials and metadata were not filtered")
	}
	for _, ref := range []string{"data:image/png,xxx", "file:///private/path", "https://example.com/known%2Dfixture-secret", secret} {
		input[0].Reference = ref
		if got, complete := cleanOpenCodeAttachments(raw(input), marker, false, nil, []string{secret}); complete || len(got) != 0 {
			t.Errorf("potentially sensitive/invalid reference was retained: %q", ref)
		}
	}
}
