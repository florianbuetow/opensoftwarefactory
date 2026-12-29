package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

import "opensoftwarefactory/orchestrator/pipeline"

// Assignments are active worker leases. Restarting the authority revokes them.
// Only the gateway can issue or check one, including for a zero-tool agent.
type workerAssignment struct {
	Workflow    string        `json:"workflow"`
	Trace       string        `json:"trace"`
	Execution   string        `json:"execution"`
	Step        string        `json:"step"`
	Agent       string        `json:"agent"`
	Activity    string        `json:"activity"`
	Attempt     string        `json:"attempt"`
	Member      string        `json:"member,omitempty"`
	Workspace   string        `json:"workspace,omitempty"`
	Pod         string        `json:"pod,omitempty"`
	Pods        []assignedPod `json:"pods,omitempty"`
	ManifestRef string        `json:"manifest_ref,omitempty"`
	Settings    AgentSettings `json:"settings"`
}

type assignedPod struct {
	Alias     string             `json:"alias"`
	PodID     string             `json:"pod_id"`
	Access    string             `json:"access"`
	Checkouts []assignedCheckout `json:"checkouts,omitempty"`
}

type assignedCheckout struct {
	Alias    string `json:"alias"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type assignmentManifest struct {
	TraceID       string        `json:"trace_id"`
	Creator       string        `json:"creator"`
	Execution     string        `json:"execution"`
	Step          string        `json:"step"`
	Member        string        `json:"member,omitempty"`
	Pods          []assignedPod `json:"pods"`
	SchemaVersion int           `json:"schema_version"`
}

func assignmentIdentity(h http.Header) workerAssignment {
	return workerAssignment{
		Workflow: h.Get("X-Workflow-Ref"), Trace: h.Get("X-Trace-Id"), Execution: h.Get("X-Execution-Id"), Step: h.Get("X-Step-Id"), Agent: h.Get("X-Agent-Ref"),
		Activity: h.Get("X-Activity-Id"), Attempt: h.Get("X-Activity-Attempt"), Member: h.Get("X-Factory-Member"), Workspace: h.Get("X-Factory-Workspace"), Pod: h.Get("X-Factory-Pod"), ManifestRef: h.Get("X-Factory-Manifest-Ref"),
	}
}

func (s *server) bindAssignmentManifest(r *http.Request, identity *workerAssignment) error {
	if identity.ManifestRef == "" {
		return nil
	}
	prefix := pipeline.RunPrefix(identity.Trace) + "/"
	if !strings.HasPrefix(identity.ManifestRef, prefix) || strings.Contains(identity.ManifestRef, "..") {
		return errors.New("workspace manifest is outside this run")
	}
	raw, err := s.blobs.Get(r.Context(), identity.ManifestRef)
	if err != nil {
		return err
	}
	var manifest assignmentManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return errors.New("workspace manifest is invalid")
	}
	if manifest.SchemaVersion != 1 || manifest.TraceID != identity.Trace || manifest.Creator != teamCommsCreator || manifest.Execution != identity.Execution || manifest.Step != identity.Step || manifest.Member != identity.Member {
		return errors.New("workspace manifest does not belong to this assignment")
	}
	aliases := make(map[string]bool, len(manifest.Pods))
	for _, pod := range manifest.Pods {
		if pod.Alias == "" || pod.PodID == "" || aliases[pod.Alias] || (pod.Access != "read" && pod.Access != "write") {
			return errors.New("workspace manifest has an invalid pod")
		}
		aliases[pod.Alias] = true
		checkouts := map[string]bool{}
		for _, checkout := range pod.Checkouts {
			if checkout.Alias == "" || checkouts[checkout.Alias] {
				return errors.New("workspace manifest has an invalid checkout")
			}
			checkouts[checkout.Alias] = true
		}
	}
	identity.Pod = ""
	identity.Pods = manifest.Pods
	return nil
}

func (s *server) validateAssignmentScope(r *http.Request, identity *workerAssignment, legacyPod string) error {
	if identity.ManifestRef == "" {
		usesPod, err := s.stepUsesLegacyPod(identity.Workflow, identity.Step)
		if err != nil {
			return err
		}
		if identity.Pod != "" && (!usesPod || identity.Pod != legacyPod) {
			return errors.New("legacy dev pod does not belong to this step")
		}
	}
	if identity.Member != "" {
		return s.validateTeamAssignment(r, identity)
	}
	if identity.Workspace == "" {
		return nil
	}
	if !strings.HasPrefix(identity.Workspace, "user-sessions/"+identity.Trace+"/") {
		return errors.New("assignment workspace is outside this run")
	}
	if s.runner == nil {
		return errors.New("session authority is unavailable")
	}
	sessions, err := s.runner.Sessions(r.Context())
	if err != nil {
		return err
	}
	for i := range sessions {
		session := &sessions[i]
		if session.TraceID != identity.Trace || session.Step != identity.Step || session.Session != identity.Workspace || session.ExecutionID != identity.Execution {
			continue
		}
		if session.Agent == identity.Agent || slices.Contains(session.Agents, identity.Agent) {
			return nil
		}
	}
	return errors.New("agent does not belong to this waiting session")
}

func (s *server) validateTeamAssignment(r *http.Request, identity *workerAssignment) error {
	if !strings.HasPrefix(identity.Workspace, "teams/"+identity.Trace+"/") {
		return errors.New("team workspace is outside this run")
	}
	raw, err := s.blobs.Get(r.Context(), identity.Workspace+"/team.json")
	if err != nil {
		return err
	}
	var team pipeline.TeamManifest
	if err := json.Unmarshal(raw, &team); err != nil {
		return err
	}
	if team.TraceID != identity.Trace || team.StepID != identity.Step {
		return errors.New("team does not belong to this assignment")
	}
	for _, member := range team.Members {
		if member.Name == identity.Member && member.Kind == pipeline.AgentMember && member.Ref == identity.Agent {
			return nil
		}
	}
	return errors.New("agent does not match the assigned team member")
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
				Agents map[string]AgentSettings `json:"agents"`
				DevPod *struct {
					ID string `json:"id"`
				} `json:"dev_pod,omitempty"`
				Finished string `json:"finished"`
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
			legacyPod := ""
			if metadata.DevPod != nil {
				legacyPod = metadata.DevPod.ID
			}
			if err := s.bindAssignmentManifest(r, &identity); err != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if err := s.validateAssignmentScope(r, &identity, legacyPod); err != nil {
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
		if !ok || current.Workflow != identity.Workflow || current.Agent != identity.Agent || current.Trace != identity.Trace || current.Step != identity.Step || current.Execution != identity.Execution || current.Attempt != identity.Attempt || current.Activity != identity.Activity || current.Member != identity.Member || current.Workspace != identity.Workspace || current.Pod != identity.Pod || current.ManifestRef != identity.ManifestRef {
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
