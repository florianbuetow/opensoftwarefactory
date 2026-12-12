package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

import "opensoftwarefactory/orchestrator/pipeline"

func TestFactoryCallerRequiresGatewayAssignmentAndExactGrant(t *testing.T) {
	const token = "assignment-token"
	s := &server{
		gatewayKey: "secret",
		assignments: map[string]workerAssignment{
			token: {Settings: AgentSettings{Tools: []string{"factory/workflow_start"}}},
		},
	}
	request := httptest.NewRequest("POST", "/api/workflows/demo/runs", http.NoBody)
	request.Header.Set("X-Factory-Caller", token)
	request.Header.Set("X-Factory-Gateway-Key", "secret")
	request.Header.Set("X-Factory-Tool", "factory/workflow_start")
	if caller, err := s.factoryCaller(request, "factory/workflow_start"); err != nil || caller == nil {
		t.Fatalf("authorized caller = %+v, %v", caller, err)
	}
	request.Header.Set("X-Factory-Tool", "factory/workflow_delete")
	if _, err := s.factoryCaller(request, "factory/workflow_start"); err == nil {
		t.Fatal("wrong tool was authorized")
	}
	request.Header.Set("X-Factory-Tool", "factory/workflow_start")
	request.Header.Set("X-Factory-Gateway-Key", "wrong")
	if _, err := s.factoryCaller(request, "factory/workflow_start"); err == nil {
		t.Fatal("wrong gateway key was authorized")
	}
}

func TestFactoryCallerCannotDelegateToolsItDoesNotHold(t *testing.T) {
	def := pipeline.Definition{Name: "target", Version: 1, Steps: []pipeline.Step{{ID: "work", Service: pipeline.AgentService, Agent: "worker@v1"}}}
	c := Config{Workflows: []pipeline.Definition{def}}
	s := &server{agents: func(context.Context, string) (AgentSettings, error) {
		return AgentSettings{Tools: []string{"factory/skill_update"}}, nil
	}}
	caller := &workerAssignment{Settings: AgentSettings{Tools: []string{"factory/workflow_start"}}}
	if err := s.callerMayRun(t.Context(), caller, c, &def); err == nil {
		t.Fatal("caller delegated a grant it does not hold")
	}
	caller.Settings.Tools = append(caller.Settings.Tools, "factory/skill_update")
	if err := s.callerMayRun(t.Context(), caller, c, &def); err != nil {
		t.Fatalf("matching grants refused: %v", err)
	}
}

func TestAssignmentDelegationIncludesSkillAndCommandAuthority(t *testing.T) {
	caller := AgentSettings{Tools: []string{"devpod/run_command"}, Commands: []string{"git status"}, Skills: map[string]string{"test/docs": "v1"}, DelegableSkills: []string{"test/docs@v2"}}
	target := AgentSettings{Tools: caller.Tools, Commands: caller.Commands, Skills: map[string]string{"test/docs": "v1"}}
	if !caller.mayDelegate(&target) {
		t.Fatal("matching authority refused")
	}
	target.Skills["test/docs"] = "v2"
	if !caller.mayDelegate(&target) {
		t.Fatal("authorized candidate skill refused")
	}
	target.Skills["test/docs"] = "v3"
	if caller.mayDelegate(&target) {
		t.Fatal("ungranted skill version accepted")
	}
	target.Skills = nil
	target.Commands = []string{"git *"}
	if caller.mayDelegate(&target) {
		t.Fatal("broader commands accepted")
	}
	target.Commands = nil
	target.DelegableSkills = []string{"test/other@v1"}
	if caller.mayDelegate(&target) {
		t.Fatal("broader delegation accepted")
	}
}
