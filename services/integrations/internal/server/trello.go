package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

import "opensoftwarefactory/integrations/internal/providers/trello"

// The browser holds the short-lived PKCE verifier. OAuth tokens stay in the
// connector Secret. The instance revision prevents attaching a stale consent.
type consent struct {
	ID, Revision, Verifier, ClientID string
	Expires                          int64
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (c consent) state() string {
	return digest(c.Verifier + "\x00" + c.ID + "\x00" + c.Revision)
}

// The redirect carries only the authorization result. The originating tab
// supplies the verifier in a same-origin POST and removes the fragment.
func trelloCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q := r.URL.Query()
	if q.Get("state") == "" {
		http.Error(w, "Missing Trello consent", http.StatusBadRequest)
		return
	}
	result := url.Values{"state": {q.Get("state")}}
	if !q.Has("error") {
		result.Set("code", q.Get("code"))
	}
	http.Redirect(w, r, "/#connectors/trello?"+result.Encode(), http.StatusSeeOther)
}

func (s *Server) trelloConsent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	provider, registered := s.registry.Get("trello")
	p, ok := provider.(*trello.Provider)
	if !registered || !ok {
		http.Error(w, "Trello connector unavailable", http.StatusServiceUnavailable)
		return
	}

	if id := r.PathValue("id"); id != "" {
		s.beginConsent(w, r, p, id)
		return
	}
	var result struct {
		Code    string  `json:"code"`
		State   string  `json:"state"`
		Consent consent `json:"consent"`
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || json.NewDecoder(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)).Decode(&result) != nil {
		http.Error(w, "Invalid Trello consent", http.StatusBadRequest)
		return
	}
	pending := &result.Consent
	if pending.Verifier == "" || pending.Expires <= s.now().Unix() || pending.state() != result.State || result.Code == "" {
		http.Error(w, "Invalid or expired Trello consent", http.StatusBadRequest)
		return
	}
	s.completeConsent(w, r, p, pending, result.Code)
}

func (s *Server) beginConsent(w http.ResponseWriter, r *http.Request, p *trello.Provider, id string) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if inst.Kind != p.Kind() || !inst.Enabled {
		http.Error(w, "An enabled Trello connector is required", http.StatusUnprocessableEntity)
		return
	}
	var random [32]byte
	if _, err = rand.Read(random[:]); err != nil {
		http.Error(w, "Cannot start consent", http.StatusInternalServerError)
		return
	}
	pending := consent{ID: id, Revision: inst.Revision, Verifier: base64.RawURLEncoding.EncodeToString(random[:]), Expires: s.now().Add(s.cfg.TrelloConsent).Unix()}
	target, clientID, err := p.Start(r.Context(), inst.Config, pending.state(), digest(pending.Verifier))
	if err != nil {
		http.Error(w, "Trello OAuth registration failed", http.StatusBadGateway)
		return
	}
	pending.ClientID = clientID
	writeJSON(w, http.StatusOK, map[string]any{"url": target, "consent": pending})
}

func (s *Server) completeConsent(w http.ResponseWriter, r *http.Request, p *trello.Provider, pending *consent, code string) {
	inst, status, err := s.loadInstanceForRequest(r.Context(), pending.ID)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if inst.Kind != p.Kind() || !inst.Enabled || inst.Revision != pending.Revision {
		http.Error(w, "Connector changed. Authorize again.", http.StatusConflict)
		return
	}
	mat, err := p.Exchange(r.Context(), pending.ClientID, code, pending.Verifier)
	if err != nil {
		http.Error(w, "Trello authorization exchange failed", http.StatusBadGateway)
		return
	}
	if err = s.secrets.ApplySecret(r.Context(), SecretName(inst.ID), connectorLabels(inst.Kind, inst.ID), mat); err != nil {
		http.Error(w, "Cannot store Trello credentials", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
