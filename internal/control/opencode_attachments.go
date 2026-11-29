package control

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ronigooja/Zoe/internal/modelmonitor"
)

type openCodeAttachment struct {
	Start     int    `json:"start"`
	End       int    `json:"end"`
	Kind      string `json:"kind"`
	MediaType string `json:"media_type,omitempty"`
	Filename  string `json:"filename,omitempty"`
	Data      string `json:"data,omitempty"`
	Reference string `json:"reference,omitempty"`
}

var openCodeAttachmentMarkers = map[string]string{
	"image": "[Image attachment]",
	"audio": "[Audio attachment]",
	"file":  "[File attachment]",
}

func hasOpenCodeAttachmentMarker(text string) bool {
	for _, marker := range openCodeAttachmentMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return strings.Contains(text, "[non-text attachment]")
}

func cleanOpenCodeAttachments(raw json.RawMessage, text string, textChanged bool, spans []modelmonitor.RequestSpan, secrets []string) ([]openCodeAttachment, bool) {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return nil, false
	}
	if textChanged {
		return nil, len(entries) == 0
	}
	var attachments []openCodeAttachment
	for _, entry := range entries {
		var in struct {
			Start     *int            `json:"start"`
			End       *int            `json:"end"`
			Kind      string          `json:"kind"`
			MediaType json.RawMessage `json:"media_type"`
			Filename  json.RawMessage `json:"filename"`
			Data      json.RawMessage `json:"data"`
			Reference json.RawMessage `json:"reference"`
		}
		d := json.NewDecoder(bytes.NewReader(entry))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil || in.Start == nil || in.End == nil || (in.Data == nil) == (in.Reference == nil) {
			continue
		}
		attachment := openCodeAttachment{Start: *in.Start, End: *in.End, Kind: in.Kind}
		if !openCodeAttachmentRange(text, attachment) {
			continue
		}
		mediaType, mediaTypeOK := monitorBodyString(in.MediaType)
		filename, filenameOK := monitorBodyString(in.Filename)
		if in.MediaType != nil && !mediaTypeOK || in.Filename != nil && !filenameOK {
			continue
		}
		if in.Data != nil {
			data, ok := monitorBodyString(in.Data)
			if !ok || !validOpenCodeAttachmentData(data, secrets) {
				continue
			}
			attachment.Data = data
		} else {
			ref, _ := monitorBodyString(in.Reference)
			attachment.Reference = cleanOpenCodeAttachmentReference(ref, secrets)
			if attachment.Reference == "" {
				continue
			}
		}
		attachment.MediaType = cleanOpenCodeAttachmentMetadata(mediaType, secrets)
		attachment.Filename = cleanOpenCodeAttachmentMetadata(filename, secrets)
		attachments = append(attachments, attachment)
	}

	// Reject ambiguous associations and markers inside indexed message content.
	slices.SortFunc(attachments, func(a, b openCodeAttachment) int { return cmp.Compare(a.Start, b.Start) })
	spans = slices.Clone(spans)
	slices.SortFunc(spans, func(a, b modelmonitor.RequestSpan) int { return cmp.Compare(a.Start, b.Start) })
	kept := attachments[:0]
	span := 0
	for i, attachment := range attachments {
		for span < len(spans) && (spans[span].End <= attachment.Start || spans[span].End <= spans[span].Start) {
			span++
		}
		if i > 0 && attachments[i-1].End > attachment.Start || i+1 < len(attachments) && attachments[i+1].Start < attachment.End ||
			span < len(spans) && spans[span].Start < attachment.End {
			continue
		}
		kept = append(kept, attachment)
	}
	return kept, len(kept) == len(entries)
}

func openCodeAttachmentRange(text string, attachment openCodeAttachment) bool {
	start, end := attachment.Start, attachment.End
	marker := openCodeAttachmentMarkers[attachment.Kind]
	return marker != "" && start >= 0 && end > start && end <= len(text) && text[start:end] == marker &&
		(start == 0 || strings.HasSuffix(text[:start], "\n\n")) && (end == len(text) || strings.HasPrefix(text[end:], "\n\n"))
}

func validOpenCodeAttachmentData(data string, secrets []string) bool {
	if data == "" || strings.ContainsAny(data, "\r\n") {
		return false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(data)
	if err != nil || len(decoded) == 0 {
		return false
	}
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(decoded, []byte(secret)) {
			return false
		}
	}
	return true
}

func cleanOpenCodeAttachmentMetadata(value string, secrets []string) string {
	if strings.IndexFunc(value, unicode.IsControl) != -1 {
		return ""
	}
	return cleanOpenCodeSetting(value, secrets).(string)
}

var openCodeAttachmentFileID = regexp.MustCompile(`^(?:files/)?[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func cleanOpenCodeAttachmentReference(ref string, secrets []string) string {
	if openCodeAttachmentFileID.MatchString(ref) {
		if cleanOpenCodeAttachmentMetadata(ref, secrets) == ref {
			return ref
		}
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.Opaque != "" || strings.Contains(ref, `\`) {
		return ""
	}
	u.User = nil
	u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
	ref = u.String()
	if cleanOpenCodeAttachmentMetadata(ref, secrets) != ref || cleanOpenCodeAttachmentMetadata(u.Path, secrets) != u.Path {
		return ""
	}
	return ref
}
