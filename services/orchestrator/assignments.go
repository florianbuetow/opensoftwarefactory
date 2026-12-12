package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

// Assignments are active worker leases. Restarting the authority revokes them.
// Only the gateway can issue or check one, including for a zero-tool agent.
type workerAssignment struct {
	Workflow  string        `json:"workflow"`
	Trace     string        `json:"trace"`
	Execution string        `json:"execution"`
	Step      string        `json:"step"`
	Agent     string        `json:"agent"`
	Activity  string        `json:"activity"`
	Attempt   string        `json:"attempt"`
	Member    string        `json:"member,omitempty"`
	Workspace string        `json:"workspace,omitempty"`
	Pod       string        `json:"pod,omitempty"`
	Settings  AgentSettings `json:"settings"`
}

func assignmentIdentity(h http.Header) workerAssignment {
	return workerAssignment{
		Workflow: h.Get("X-Workflow-Ref"), Trace: h.Get("X-Trace-Id"), Execution: h.Get("X-Execution-Id"), Step: h.Get("X-Step-Id"), Agent: h.Get("X-Agent-Ref"),
		Activity: h.Get("X-Activity-Id"), Attempt: h.Get("X-Activity-Attempt"), Member: h.Get("X-Factory-Member"), Workspace: h.Get("X-Factory-Workspace"), Pod: h.Get("X-Factory-Pod"),
	}
}

func (s *server) registerAssignments(mux *http.ServeMux) {
	if s.assignments == nil {
		s.assignments = make(map[string]workerAssignment)
	}
	mux.HandleFunc("/internal/assignment", func(w http.ResponseWriter, r *http.Request) {
		if s.gatewayKey == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.gatewayKey)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		identity := assignmentIdentity(r.Header)
		if !isTraceID(identity.Trace) || identity.Workflow == "" || identity.Agent == "" || identity.Step == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		token := r.Header.Get("X-Factory-Assignment")
		if r.Method == http.MethodPost {
			var metadata struct {
				Agents   map[string]AgentSettings `json:"agents"`
				Finished string                   `json:"finished"`
			}
			if err := s.readRunJSON(r, identity.Trace, pipeline.MetadataFile, &metadata); err != nil {
				s.failReplayRead(w, err)
				return
			}
			settings, ok := metadata.Agents[identity.Agent]
			assigned, assignmentErr := s.agentAssignedToStep(r.Context(), identity.Trace, identity.Workflow, identity.Step, identity.Agent)
			if assignmentErr != nil {
				s.fail(w, http.StatusBadGateway, assignmentErr)
				return
			}
			if !ok || !assigned || metadata.Finished != "" || settings.TimeoutSeconds <= 0 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			identity.Settings = settings
			var key [32]byte
			if _, err := rand.Read(key[:]); err != nil {
				s.fail(w, http.StatusInternalServerError, err)
				return
			}
			token = hex.EncodeToString(key[:])
			s.assignmentMu.Lock()
			s.assignments[token] = identity
			s.assignmentMu.Unlock()
			time.AfterFunc(time.Duration(settings.TimeoutSeconds)*time.Second, func() { s.assignmentMu.Lock(); delete(s.assignments, token); s.assignmentMu.Unlock() })
			w.Header().Set("X-Factory-Assignment", token)
			writeJSON(w, http.StatusOK, identity)
			return
		}
		s.assignmentMu.Lock()
		current, ok := s.assignments[token]
		if !ok || current.Workflow != identity.Workflow || current.Agent != identity.Agent || current.Trace != identity.Trace || current.Step != identity.Step || current.Execution != identity.Execution || current.Attempt != identity.Attempt || current.Activity != identity.Activity || current.Member != identity.Member || current.Workspace != identity.Workspace || current.Pod != identity.Pod {
			s.assignmentMu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method == http.MethodDelete {
			delete(s.assignments, token)
		}
		s.assignmentMu.Unlock()
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, current)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}
