package pipeline

import (
	"testing"
)

func TestValidateFunctionStepAndRefs(t *testing.T) {
	valid := &Definition{
		Name: "test/fn-demo",
		Steps: []Step{
			{ID: "export", Service: FunctionService, Function: "test/export@v1"},
			{
				ID:        "summarize",
				Service:   FunctionService,
				Function:  "test/summarize@v2",
				DependsOn: []string{"export"},
				Params:    map[string]any{"minimum_rows": 10},
				Files: []FileBinding{
					{Name: "report", From: "export", Pointer: "/report/artifact_id"},
				},
			},
		},
	}
	if err := Validate(valid); err != nil {
		t.Fatalf("expected valid function workflow, got %v", err)
	}
	refs := FunctionRefs(*valid)
	if len(refs) != 2 || refs[0] != "test/export@v1" || refs[1] != "test/summarize@v2" {
		t.Fatalf("unexpected FunctionRefs: %v", refs)
	}

	invalidCases := []struct {
		def  *Definition
		name string
	}{
		{
			name: "missing version pin",
			def:  &Definition{Name: "test/bad1", Steps: []Step{{ID: "s", Service: FunctionService, Function: "test/score"}}},
		},
		{
			name: "invalid JSON pointer",
			def:  &Definition{Name: "test/bad2", Steps: []Step{{ID: "s", Service: FunctionService, Function: "test/score@v1", Files: []FileBinding{{Name: "f", From: "input", Pointer: "no-slash"}}}}},
		},
		{
			name: "bad escape in JSON pointer",
			def:  &Definition{Name: "test/bad3", Steps: []Step{{ID: "s", Service: FunctionService, Function: "test/score@v1", Files: []FileBinding{{Name: "f", From: "input", Pointer: "/a~2b"}}}}},
		},
		{
			name: "duplicate file binding name",
			def: &Definition{Name: "test/bad4", Steps: []Step{{ID: "s", Service: FunctionService, Function: "test/score@v1", Files: []FileBinding{
				{Name: "f", From: "input", Pointer: "/a"},
				{Name: "f", From: "input", Pointer: "/b"},
			}}}},
		},
		{
			name: "file binding from non-dependency",
			def: &Definition{Name: "test/bad5", Steps: []Step{
				{ID: "a", Service: FunctionService, Function: "test/a@v1"},
				{ID: "b", Service: FunctionService, Function: "test/b@v1", DependsOn: []string{"a"}, Files: []FileBinding{{Name: "f", From: "missing", Pointer: "/x"}}},
			}},
		},
		{
			name: "function fields on non-function step",
			def:  &Definition{Name: "test/bad6", Steps: []Step{{ID: "a", Service: AgentService, Agent: "test/echo@v1", Function: "test/a@v1"}}},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(tc.def); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
