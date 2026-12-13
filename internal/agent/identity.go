package agent

import (
	"fmt"
	"net/http"
	"strings"
)

const (
	HeaderAgentIdentityKind = "X-Neko-Agent-Identity-Kind"
	HeaderAgentID           = "X-Neko-Agent-Id"
	HeaderAgentRoom         = "X-Neko-Agent-Room"
	HeaderAgentLabel        = "X-Neko-Agent-Label"
	HeaderAgentEditURL      = "X-Neko-Agent-Edit-Url"
	HeaderAgentNotice       = "X-Neko-Agent-Notice"

	hexUpper = "0123456789ABCDEF"
)

// AgentIdentity describes the caller's current identity in Neko (either a
// pending approval request or an active temporary CDP key) and where it can be
// edited or withdrawn.
type AgentIdentity struct {
	Kind      string `json:"kind"` // "pending_request" | "active_key"
	ID        string `json:"id"`   // request_id | key_id
	RoomName  string `json:"room_name"`
	Label     string `json:"label"`
	EditURL   string `json:"edit_url,omitempty"`
	CancelURL string `json:"cancel_url,omitempty"`
	Notice    string `json:"notice"`
}

// encodeHeaderValue keeps printable ASCII (0x20..0x7E except '%') readable
// while percent-encoding '%', control characters, and non-ASCII UTF-8 bytes so
// HTTP/1.1 parsers (Node, Python, Nginx, Go) never reject UTF-8 labels.
func encodeHeaderValue(s string) string {
	needsEncode := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7E || c == '%' {
			needsEncode = true
			break
		}
	}
	if !needsEncode {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7E || c == '%' {
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&0x0F])
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// encodeHeaderURL preserves already-encoded URLs (including '%') while
// percent-encoding control characters and non-ASCII bytes.
func encodeHeaderURL(s string) string {
	needsEncode := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7E {
			needsEncode = true
			break
		}
	}
	if !needsEncode {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7E {
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&0x0F])
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func setAgentIdentityHeaders(h http.Header, id AgentIdentity) {
	h.Set(HeaderAgentIdentityKind, encodeHeaderValue(id.Kind))
	h.Set(HeaderAgentID, encodeHeaderValue(id.ID))
	h.Set(HeaderAgentRoom, encodeHeaderValue(id.RoomName))
	h.Set(HeaderAgentLabel, encodeHeaderValue(id.Label))
	if id.EditURL != "" {
		h.Set(HeaderAgentEditURL, encodeHeaderURL(id.EditURL))
	} else {
		h.Del(HeaderAgentEditURL)
	}
	h.Set(HeaderAgentNotice, encodeHeaderValue(id.Notice))
}

func (m *Manager) roomBaseString(r *http.Request, room string) string {
	if base, err := m.roomURL(r, room); err == nil {
		return base.String()
	}
	return "/rooms/" + room + "/"
}

func (m *Manager) pendingRequestIdentityWithBase(base, room, requestID, label string, status requestStatus) AgentIdentity {
	if status == requestStatusPending {
		reqURL := base + "agent/requests/" + requestID
		notice := `Verify your pending identity label; PATCH edit_url to update label/ttl_seconds/sliding or DELETE cancel_url to withdraw.`
		if label == "" {
			notice = `Pending request has no label; PATCH edit_url with {"label":"<agent-name>: <brief-task>"} or DELETE cancel_url to withdraw.`
		}
		return AgentIdentity{
			Kind:      "pending_request",
			ID:        requestID,
			RoomName:  room,
			Label:     label,
			EditURL:   reqURL,
			CancelURL: reqURL,
			Notice:    notice,
		}
	}
	return AgentIdentity{
		Kind:     "pending_request",
		ID:       requestID,
		RoomName: room,
		Label:    label,
		Notice:   fmt.Sprintf("Request is %s and can no longer be edited or cancelled.", status),
	}
}

func (m *Manager) pendingRequestIdentity(r *http.Request, room, requestID, label string, status requestStatus) AgentIdentity {
	return m.pendingRequestIdentityWithBase(m.roomBaseString(r, room), room, requestID, label, status)
}

func (m *Manager) activeKeyIdentityWithBase(base, room, keyID, label string) AgentIdentity {
	editURL := base + "agent/me"
	notice := `Verify this active key label matches your identity and current task; PATCH edit_url with {"label":"..."} if your identity or purpose changes.`
	if label == "" {
		notice = `Active key has no label; PATCH edit_url with {"label":"<agent-name>: <brief-task>"} to identify yourself and your current task.`
	}
	return AgentIdentity{
		Kind:     "active_key",
		ID:       keyID,
		RoomName: room,
		Label:    label,
		EditURL:  editURL,
		Notice:   notice,
	}
}

func (m *Manager) activeKeyIdentity(r *http.Request, meta KeyMetadata) AgentIdentity {
	return m.activeKeyIdentityWithBase(m.roomBaseString(r, meta.RoomName), meta.RoomName, meta.KeyID, meta.Label)
}
