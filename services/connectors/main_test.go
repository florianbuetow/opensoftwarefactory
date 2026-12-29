package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	builder = "course/builder@v1"
	secret  = "repository-token-of-the-test"
)

func TestRepositoriesAreStoredAndTheTokenIsNeverReturned(t *testing.T) {
	w := newWorld(t)
	status, out := w.call("PUT", "/api/git/repositories/claims", map[string]any{
		"kind": "github", "url": "https://github.com/acme/claims.git", "credential": "read-write", "token": secret,
	})
	if status != 200 {
		t.Fatalf("status %d: %v", status, out)
	}
	want := map[string]any{
		"name": "claims", "kind": "github", "url": "https://github.com/acme/claims.git", "default_branch": "main",
		"instance": "https://github.com", "namespace": "acme", "remote_id": hashedRemoteID("github", "acme/claims"),
		"setup_command": "", "timeout_seconds": 1800.0, "timeout_mode": "since_last_usage", "approve_publish": true, "credential": "read-write",
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("stored repository = %v, want %v", out, want)
	}
	if got := w.kube.secret("git-claims", "token"); got != secret {
		t.Fatalf("token in the Secret = %q", got)
	}
	_, listed := w.raw("GET", "/api/git/repositories", nil)
	_, single := w.raw("GET", "/api/git/repositories/claims", nil)
	for _, text := range []string{string(listed), string(single), w.blobs.all()} {
		if strings.Contains(text, secret) || strings.Contains(text, `"token"`) {
			t.Fatalf("the token leaked: %s", text)
		}
	}
	if repos := w.list("/api/git/repositories"); len(repos) != 1 || repos[0]["name"] != "claims" {
		t.Fatalf("listed %v", repos)
	}
	if !strings.Contains(w.blobs.get("connectors/git/claims.json"), `"credential": "read-write"`) {
		t.Fatalf("blob = %s", w.blobs.get("connectors/git/claims.json"))
	}

	// An edit without a token keeps the stored one.
	if status, out = w.call("PUT", "/api/git/repositories/claims", map[string]any{"kind": "github", "url": "https://github.com/acme/claims", "credential": "read", "timeout_seconds": 300, "timeout_mode": "after_start", "approve_publish": false}); status != 200 {
		t.Fatalf("edit: status %d: %v", status, out)
	}
	if out["timeout_seconds"] != 300.0 || out["timeout_mode"] != "after_start" || out["approve_publish"] != false || w.kube.secret("git-claims", "token") != secret {
		t.Fatalf("edit = %v, token %q", out, w.kube.secret("git-claims", "token"))
	}
	// Without a credential the token is removed.
	if status, _ = w.call("PUT", "/api/git/repositories/claims", map[string]any{"kind": "github", "url": "https://github.com/acme/claims", "credential": "none"}); status != 200 {
		t.Fatalf("status %d", status)
	}
	if len(w.kube.names(w.kube.secrets)) != 0 {
		t.Fatalf("secrets left: %v", w.kube.names(w.kube.secrets))
	}
	// A credential needs a token.
	if status, out = w.call("PUT", "/api/git/repositories/claims", map[string]any{"url": "https://github.com/acme/claims", "credential": "read"}); status != 400 {
		t.Fatalf("credential without token: status %d: %v", status, out)
	}
	if status, _ = w.call("DELETE", "/api/git/repositories/claims", nil); status != 204 {
		t.Fatalf("delete: status %d", status)
	}
	if status, _ = w.call("GET", "/api/git/repositories/claims", nil); status != 404 {
		t.Fatalf("after delete: status %d", status)
	}
	if len(w.kube.denied) != 0 {
		t.Fatalf("requests outside the dev pod namespace: %v", w.kube.denied)
	}
}

func TestProviderRepositoriesHaveStableRemoteIdentity(t *testing.T) {
	w := newWorld(t)
	cases := []struct {
		name, kind, cloneURL, instance, namespace, remoteID string
	}{
		{"gitlab", "gitlab", "https://gitlab.example/acme/platform/app.git", "https://gitlab.example", "acme/platform", "project-314"},
		{"forgejo", "forgejo", "https://codeberg.org/acme/app.git", "https://codeberg.org", "acme", "acme/app"},
		{"gitea", "gitea", "https://git.example/acme/app.git", "https://git.example", "acme", "42"},
		{"bitbucket", "bitbucket", "https://bitbucket.org/acme/app.git", "https://bitbucket.org", "acme", "{repository-uuid}"},
		{"azure", "azure", "https://dev.azure.com/acme/platform/_git/app", "https://dev.azure.com/acme", "platform", "repository-uuid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, out := w.call("PUT", "/api/git/repositories/"+tc.name, map[string]any{
				"kind": tc.kind, "url": tc.cloneURL, "instance": tc.instance,
				"namespace": tc.namespace, "remote_id": tc.remoteID,
			})
			if status != http.StatusOK {
				t.Fatalf("status %d: %v", status, out)
			}
			if out["instance"] != tc.instance || out["namespace"] != tc.namespace || out["remote_id"] != tc.remoteID {
				t.Fatalf("identity = %v", out)
			}
		})
	}
	for name, body := range map[string]map[string]any{
		"wrong-host":  {"kind": "gitlab", "url": "https://gitlab.example/acme/app.git", "instance": "https://other.example"},
		"wrong-path":  {"kind": "forgejo", "url": "https://codeberg.org/group/subgroup/app.git"},
		"wrong-azure": {"kind": "azure", "url": "https://dev.azure.com/acme/platform/app"},
		"credentials": {"kind": "gitea", "url": "https://token@git.example/acme/app.git"},
	} {
		if status, out := w.call("PUT", "/api/git/repositories/"+name, body); status != http.StatusBadRequest || out["error"] == "" {
			t.Fatalf("%s: status %d: %v", name, status, out)
		}
	}
}

func TestLegacyRepositoryIdentityIsNormalizedOnReadWithoutRewriting(t *testing.T) {
	w := newWorld(t)
	legacy := repository{Name: "legacy", Kind: kindPlain, URL: "http://git-host:8080/legacy.git", DefaultBranch: "main", Credential: credentialNone, TimeoutSeconds: 1800, TimeoutMode: timeoutModeSinceLastUsage}
	if err := w.s.blobs.putJSON(t.Context(), repositoryObject(legacy.Name), legacy, "test", ""); err != nil {
		t.Fatal(err)
	}
	before := w.blobs.get(repositoryObject(legacy.Name))
	status, got := w.call(http.MethodGet, "/api/git/repositories/legacy", nil)
	if status != http.StatusOK || got["instance"] != "http://git-host:8080" || got["remote_id"] != "legacy" {
		t.Fatalf("status %d: %v", status, got)
	}
	if after := w.blobs.get(repositoryObject(legacy.Name)); after != before {
		t.Fatalf("legacy record was rewritten: %s", after)
	}

	status, got = w.call(http.MethodPut, "/api/git/repositories/verified", map[string]any{
		"kind": kindGitHub, "url": "https://github.com/acme/verified.git", "github_repository_id": 9001,
	})
	if status != http.StatusOK || got["remote_id"] != "9001" {
		t.Fatalf("verified GitHub identity: status %d: %v", status, got)
	}
	status, got = w.call(http.MethodPut, "/api/git/repositories/unverified", map[string]any{
		"kind": kindGitHub, "url": "https://github.com/acme/unverified.git", "remote_id": "user-supplied",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("user-supplied GitHub identity accepted: %d %v", status, got)
	}
}

func TestRepositoryDefaultsAndValidation(t *testing.T) {
	w := newWorld(t)
	status, out := w.call("PUT", "/api/git/repositories/claims-build", map[string]any{"url": "http://git-host:8080/claims-build.git"})
	want := map[string]any{
		"name": "claims-build", "kind": "plain", "url": "http://git-host:8080/claims-build.git", "default_branch": "main",
		"instance": "http://git-host:8080", "remote_id": "claims-build",
		"setup_command": "", "timeout_seconds": 1800.0, "timeout_mode": "since_last_usage", "approve_publish": false, "credential": "none",
	}
	if status != 200 || !reflect.DeepEqual(out, want) {
		t.Fatalf("status %d: %v", status, out)
	}
	for name, body := range map[string]map[string]any{
		"Bad_Name": {"url": "http://git-host:8080/x.git"},
		"no-url":   {},
		"kind":     {"url": "http://git-host:8080/x.git", "kind": "gitlab"},
		"cred":     {"url": "http://git-host:8080/x.git", "credential": "admin"},
		"timeout":  {"url": "http://git-host:8080/x.git", "timeout_seconds": 0},
		"mode":     {"url": "http://git-host:8080/x.git", "timeout_mode": "forever"},
		"github":   {"url": "https://github.com/only-owner", "kind": "github"},
	} {
		if status, out := w.call("PUT", "/api/git/repositories/"+name, body); status != 400 || out["error"] == "" {
			t.Fatalf("%s: status %d: %v", name, status, out)
		}
	}
}

func TestCreatingADevPodClonesSetsUpProtectsAndLimitsTheNetwork(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"setup_command": "pip install -r requirements.txt", "credential": "read-write", "token": secret})
	status, out := w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "source_branch": "main", "work_branch": "agent/payment-date-1234abcd", "run": "run-1",
		"protected": []string{"tests/**", "verify.sh"},
		"rules":     []map[string]any{{"tool": "write_file", "path": "src/panel/**", "matches": "rejection ?reason", "message": "Blocked by CL-7."}},
	})
	if status != 200 || out["reused"] != false || out["start_commit"] != fakeStartCommit || out["work_branch"] != "agent/payment-date-1234abcd" {
		t.Fatalf("status %d: %v", status, out)
	}
	id := as[string](t, out["id"])
	if got, want := w.pod.called(), []string{"clone", "run:pip install -r requirements.txt", "protect"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("calls into the pod = %v, want %v", got, want)
	}
	clone := w.pod.bodies["/clone"]
	if clone["url"] != "http://git-host:8080/claims-build.git" || clone["source_branch"] != defaultBranch || clone["work_branch"] != "agent/payment-date-1234abcd" || clone["author_email"] != authorEmail {
		t.Fatalf("clone = %v", clone)
	}
	if got := fmt.Sprint(w.pod.bodies["/protect"]["paths"]); got != "[tests/** verify.sh]" {
		t.Fatalf("protect = %s", got)
	}

	// The pod is what the plan says.
	var pod struct {
		Metadata struct{ Labels map[string]string }
		Spec     struct {
			AutomountServiceAccountToken *bool
			DNSConfig                    struct{ Searches []string }
			Volumes                      []map[string]any
			Containers                   []struct {
				Name, Image, ImagePullPolicy string
				Command                      []string
				Env                          []map[string]any
				Resources                    struct{ Limits map[string]string }
				VolumeMounts                 []struct{ Name, MountPath string }
				SecurityContext              struct {
					Capabilities struct{ Add, Drop []string }
					RunAsUser    int
				}
			}
		}
	}
	data, _ := json.Marshal(w.kube.pods["devpod-"+id])
	if err := json.Unmarshal(data, &pod); err != nil {
		t.Fatal(err)
	}
	if pod.Metadata.Labels["app"] != "devpod" || pod.Metadata.Labels["devpod-id"] != id {
		t.Fatalf("labels = %v", pod.Metadata.Labels)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("the pod would get a service account token")
	}
	if !reflect.DeepEqual(pod.Spec.DNSConfig.Searches, []string{"opensoftwarefactory.svc.cluster.local"}) {
		t.Fatalf("dns searches = %v", pod.Spec.DNSConfig.Searches)
	}
	work, helper := pod.Spec.Containers[0], pod.Spec.Containers[1]
	if work.Name != "work" || work.Image != "opensoftwarefactory-devpod:local" || work.ImagePullPolicy != "Never" || strings.Join(work.Command, " ") != "python /opt/devpod/toolserver.py" ||
		work.SecurityContext.RunAsUser != 1000 || work.Resources.Limits["cpu"] != "1" || work.Resources.Limits["memory"] != "1Gi" {
		t.Fatalf("work = %+v", work)
	}
	if len(work.VolumeMounts) != 1 || work.VolumeMounts[0].MountPath != "/workspace" {
		t.Fatalf("work must mount the workspace only, and never the credential: %+v", work.VolumeMounts)
	}
	if helper.Name != "git-helper" || strings.Join(helper.Command, " ") != "python /opt/devpod/githelper.py" || helper.SecurityContext.RunAsUser != 0 ||
		!reflect.DeepEqual(helper.SecurityContext.Capabilities.Drop, []string{"ALL"}) || strings.Join(helper.SecurityContext.Capabilities.Add, " ") != "CHOWN FOWNER DAC_OVERRIDE SETUID SETGID" || len(helper.VolumeMounts) != 2 || helper.VolumeMounts[1].MountPath != "/credential" {
		t.Fatalf("git-helper = %+v", helper)
	}
	if !strings.Contains(string(data), `"secretName":"git-claims-build"`) {
		t.Fatalf("the credential is not mounted from the repository's Secret: %s", data)
	}
	// Each server has a token of its own, kept in a Secret and out of the pod spec and the blob store.
	workToken, helperToken := w.kube.secret("devpod-"+id, "work-token"), w.kube.secret("devpod-"+id, "helper-token")
	if len(workToken) < 32 || len(helperToken) < 32 || workToken == helperToken {
		t.Fatalf("tokens %q %q", workToken, helperToken)
	}
	for _, text := range []string{string(data), w.blobs.all()} {
		if strings.Contains(text, workToken) || strings.Contains(text, helperToken) || strings.Contains(text, secret) {
			t.Fatalf("a token leaked: %s", text)
		}
	}
	if w.pod.count("denied") != 0 {
		t.Fatalf("a call used the wrong token: %v", w.pod.called())
	}

	// The network policy: in from the connector service, out to DNS and the repository's host.
	policy, _ := json.Marshal(w.kube.policies["devpod-"+id])
	mustContain(t, string(policy), `"podSelector":{"matchLabels":{"devpod-id":"`+id+`"}}`, `"policyTypes":["Ingress","Egress"]`,
		`"app.kubernetes.io/name":"connectors"`, `{"port":53,"protocol":"UDP"}`, `"app.kubernetes.io/name":"git-host"`,
		`"kubernetes.io/metadata.name":"opensoftwarefactory"`)

	// The record survives in the blob store, and the pod is listed.
	record := w.blobs.get("connectors/devpods/" + id + ".json")
	mustContain(t, record, `"state": "ready"`, `"start_commit": "`+fakeStartCommit+`"`, `"tests/**"`, `"Blocked by CL-7."`, `"run-1"`)
	pods := w.list("/api/devpods")
	if len(pods) != 1 || pods[0]["id"] != id || pods[0]["repository"] != "claims-build" || pods[0]["phase"] != "Running" ||
		fmt.Sprint(pods[0]["runs"]) != "[run-1]" || pods[0]["expires"] != "2026-11-17T09:30:00Z" || pods[0]["last_activity"] != "2026-11-17T09:00:00Z" {
		t.Fatalf("listed %v", pods)
	}
	if status, detail := w.call("GET", "/api/devpods/"+id, nil); status != 200 || detail["start_commit"] != fakeStartCommit || detail["state"] != "ready" {
		t.Fatalf("detail: status %d: %v", status, detail)
	}
	if len(w.kube.denied) != 0 {
		t.Fatalf("requests outside the dev pod namespace: %v", w.kube.denied)
	}
}

func TestExistingPodUsesItsNamedPortsAfterConfigurationChanges(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{})
	status, out := w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/ports", "run": "run-ports"})
	if status != http.StatusOK {
		t.Fatalf("create pod = %d: %v", status, out)
	}
	id := as[string](t, out["id"])
	w.s.forget(id)
	w.s.cfg.workPort = 19080
	w.s.cfg.helperPort = 19081
	ports := []int{}
	w.s.podURL = func(_ string, port int) string {
		ports = append(ports, port)
		return w.pod.srv.URL
	}
	if _, err := w.s.op(t.Context(), id, "list_files", map[string]any{"path": "."}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.helper(t.Context(), id, "/git", map[string]any{"args": []string{"status"}}); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(ports), "[8080 8081]"; got != want {
		t.Fatalf("resolved pod ports = %s, want %s", got, want)
	}
	for _, call := range w.pod.called() {
		if strings.HasPrefix(call, "denied:") {
			t.Fatalf("endpoint role used the wrong token: %v", w.pod.called())
		}
	}
}

func TestNetworkPolicyOfAnOutsideHostUsesItsAddresses(t *testing.T) {
	w := newWorld(t)
	policy, _ := json.Marshal(w.s.networkPolicy("abc", &repository{Name: "claims", URL: "https://github.com/acme/claims.git"}))
	mustContain(t, string(policy), `"ipBlock":{"cidr":"140.82.121.3/32"}`, `{"port":443,"protocol":"TCP"}`)
	if strings.Contains(string(policy), "0.0.0.0/0") {
		t.Fatalf("the policy opens the internet: %s", policy)
	}
}

func TestAWorkBranchThatIsTheSourceOrDefaultBranchIsRefused(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"default_branch": "main"})
	for _, body := range []map[string]any{
		{"repository": "claims-build", "source_branch": "main", "work_branch": "main", "run": "r1"},
		{"repository": "claims-build", "source_branch": "develop", "work_branch": "develop", "run": "r1"},
		{"repository": "claims-build", "source_branch": "develop", "work_branch": "main", "run": "r1"},
		{"repository": "claims-build", "work_branch": "main", "run": "r1"},
	} {
		status, out := w.call("POST", "/api/devpods", body)
		if status != 409 || !strings.Contains(as[string](t, out["error"]), "work branch") {
			t.Fatalf("%v: status %d: %v", body, status, out)
		}
	}
	if status, _ := w.call("POST", "/api/devpods", map[string]any{"repository": "unknown", "work_branch": "agent/x", "run": "r1"}); status != 404 {
		t.Fatalf("unknown repository: status %d", status)
	}
	if status, _ := w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/x"}); status != 400 {
		t.Fatalf("missing run: status %d", status)
	}
	if status, out := w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "work_branch": "agent/x", "run": "r1",
		"rules": []map[string]any{{"tool": "write_file", "matches": "(", "message": "m"}},
	}); status != 400 {
		t.Fatalf("broken rule: status %d: %v", status, out)
	}
	if len(w.kube.names(w.kube.pods)) != 0 || w.pod.count("") != 0 {
		t.Fatal("a refused request started a pod")
	}
}

func TestAFailedCreationLeavesNothingBehind(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	w.pod.failClone = true
	status, out := w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/x", "run": "r1"})
	if status != 502 || !strings.Contains(as[string](t, out["error"]), "repository not found") {
		t.Fatalf("status %d: %v", status, out)
	}
	if len(w.kube.names(w.kube.pods))+len(w.kube.names(w.kube.secrets))+len(w.kube.names(w.kube.policies)) != 0 || len(w.list("/api/devpods")) != 0 {
		t.Fatalf("left behind: pods %v secrets %v", w.kube.names(w.kube.pods), w.kube.names(w.kube.secrets))
	}
	if strings.Contains(w.blobs.all(), "connectors/devpods/") {
		t.Fatal("the record of the failed pod is still stored")
	}

	// A setup command that fails also fails the creation, with its output.
	w.pod.failClone = false
	w.repository("claims-build", map[string]any{"setup_command": "make deps"})
	w.pod.exitCodes["make deps"] = 2
	status, out = w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/x", "run": "r1"})
	if status != 502 || !strings.Contains(as[string](t, out["error"]), "exit code 2") || len(w.kube.names(w.kube.pods)) != 0 {
		t.Fatalf("status %d: %v", status, out)
	}
}

func TestEveryReadinessPhaseCleansUpBeforeFailure(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*world)
		body      map[string]any
		message   string
	}{
		{"health", func(w *world) {
			w.pod.failHealth = true
			w.s.cfg.startTimeout = 20 * time.Millisecond
			w.s.cfg.poll = time.Millisecond
		}, map[string]any{"run": "run-health"}, "did not answer"},
		{"clone", func(w *world) { w.pod.failClone = true }, map[string]any{"run": "run-clone", "repository": "claims-build", "work_branch": "agent/clone"}, "repository not found"},
		{"protection", func(w *world) { w.pod.failProtect = true }, map[string]any{"run": "run-protect", "protected": []string{"locked/**"}}, "protection failure"},
		{"network-policy", func(w *world) { w.kube.failCreateKind = "networkpolicies" }, map[string]any{"run": "run-policy"}, "networkpolicies"},
		{"record-persistence", func(w *world) { w.blobs.failPodPutAt = 2 }, map[string]any{"run": "run-persist"}, "500 Internal Server Error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.repository("claims-build", nil)
			tc.configure(w)
			status, out := w.call("POST", "/api/devpods", tc.body)
			if status != 502 || !strings.Contains(as[string](t, out["error"]), tc.message) {
				t.Fatalf("status %d: %v", status, out)
			}
			if len(w.kube.names(w.kube.pods))+len(w.kube.names(w.kube.secrets))+len(w.kube.names(w.kube.policies)) != 0 || len(w.list("/api/devpods")) != 0 {
				t.Fatalf("residual resources: pods %v secrets %v policies %v", w.kube.names(w.kube.pods), w.kube.names(w.kube.secrets), w.kube.names(w.kube.policies))
			}
		})
	}
}

func TestCanceledCloneAndLateResultLeaveNoResource(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	repo, err := w.s.loadRepository(context.Background(), "claims-build")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	w.pod.cloneStarted, w.pod.cloneRelease = started, release
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, createErr := w.s.create(ctx, &repo, nil, &createInput{Repository: repo.Name, SourceBranch: "main", WorkBranch: "agent/cancel", Run: "run-cancel", ResourceKey: "run-cancel:root:pod:1"})
		done <- createErr
	}()
	<-started
	cancel()
	createErr := <-done
	close(release)
	if !strings.Contains(createErr.Error(), "context canceled") {
		t.Fatalf("create error = %v", createErr)
	}
	if len(w.kube.names(w.kube.pods))+len(w.kube.names(w.kube.secrets))+len(w.kube.names(w.kube.policies)) != 0 || len(w.list("/api/devpods")) != 0 {
		t.Fatalf("late result left resources: pods %v secrets %v policies %v", w.kube.names(w.kube.pods), w.kube.names(w.kube.secrets), w.kube.names(w.kube.policies))
	}
}

func TestCreationReportsPrimaryAndCleanupFailures(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	w.pod.failClone = true
	w.kube.failDeleteKind = "pods"
	status, out := w.call("POST", "/api/devpods", map[string]any{"run": "run-errors", "repository": "claims-build", "work_branch": "agent/errors"})
	message := as[string](t, out["error"])
	if status != 502 || !strings.Contains(message, "repository not found") || !strings.Contains(message, "cleaning up") || !strings.Contains(message, "delete failure") {
		t.Fatalf("status %d: %v", status, out)
	}
}

func TestANamedPodIsReusedAndAnUnnamedOneIsNot(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	w.repository("claims-review", nil)
	first := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1", "name": "shared", "protected": []string{"verify.sh"}})
	status, out := w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "work_branch": "agent/b", "run": "run-2", "name": "shared",
		"protected": []string{"verify.sh", "tests/**"}, "rules": []map[string]any{{"tool": "run_command", "matches": "push", "message": "No pushing."}},
	})
	if status != 200 || out["id"] != first || out["reused"] != true || out["work_branch"] != "agent/a" || out["start_commit"] != fakeStartCommit {
		t.Fatalf("reuse: status %d: %v", status, out)
	}
	if w.pod.count("clone") != 1 || w.pod.count("protect") != 2 {
		t.Fatalf("calls %v", w.pod.called())
	}
	p, _ := w.s.pod(first)
	if !reflect.DeepEqual(p.Users, []string{"run-1", "run-2"}) || !reflect.DeepEqual(p.Protected, []string{"verify.sh", "tests/**"}) || len(p.Rules) != 1 || len(p.Holds) != 2 {
		t.Fatalf("pod after reuse = %+v", p)
	}
	// Both runs may use it now.
	if ok, _, msg := w.tool(first, "run-2", builder, "read_file", map[string]any{"path": "a.txt"}); !ok {
		t.Fatal(msg)
	}
	// The same name in another repository, and no name at all, give new pods.
	other := w.devpod(map[string]any{"repository": "claims-review", "work_branch": "agent/a", "run": "run-3", "name": "shared"})
	unnamed1 := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-4"})
	unnamed2 := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-4"})
	if other == first || unnamed1 == first || unnamed1 == unnamed2 || len(w.kube.names(w.kube.pods)) != 4 {
		t.Fatalf("pods %s %s %s %s", first, other, unnamed1, unnamed2)
	}
	// A named pod whose pod is gone is replaced.
	w.kube.mu.Lock()
	delete(w.kube.pods, "devpod-"+first)
	w.kube.mu.Unlock()
	status, out = w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/c", "run": "run-5", "name": "shared"})
	if status != 200 || out["reused"] != false || out["id"] == first {
		t.Fatalf("replace: status %d: %v", status, out)
	}
	if _, ok := w.s.pod(first); ok {
		t.Fatal("the record of the vanished pod is still there")
	}
}

func TestTwoRequestsForTheSameNameBuildOnePod(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	ids := make([]string, 4)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, out := w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": fmt.Sprintf("run-%d", i), "name": "shared"})
			ids[i], _ = out["id"].(string)
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("ids %v", ids)
		}
	}
	if len(w.kube.names(w.kube.pods)) != 1 {
		t.Fatalf("pods %v", w.kube.names(w.kube.pods))
	}
}

func TestProtectedPathsAndRulesBlockWrites(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{
		"repository": "claims-build", "work_branch": "agent/a", "run": "run-1",
		"protected": []string{"tests/**", "verify.sh"},
		"rules": []map[string]any{
			{"tool": "write_file", "path": "src/panel/**", "matches": "rejection ?reason", "message": "Blocked by CL-7: the panel must not show a rejection reason. Remove the text and write the file again."},
			{"tool": "edit_file", "path": "src/panel/**", "matches": "rejection ?reason", "message": "Blocked by CL-7 (edit)."},
			{"tool": "write_file", "path": "generated/**", "message": "Generated files are built, not written."},
		},
	})
	before := len(w.pod.called())
	refused := []struct {
		tool string
		args map[string]any
		want []string
	}{
		{"write_file", map[string]any{"path": "tests/test_panel.py", "content": "x"}, []string{"refused: write_file", `"tests/test_panel.py"`, `"tests/**"`, "protected", "report_blocked"}},
		{"edit_file", map[string]any{"path": "/workspace/verify.sh", "old_text": "a", "new_text": "b"}, []string{"refused: edit_file", `"verify.sh"`, "protected"}},
		{"write_file", map[string]any{"path": "src/../tests/deep/x.py", "content": "x"}, []string{"protected"}},
		{"write_file", map[string]any{"path": "src/panel/view.py", "content": "show the rejection reason"}, []string{"refused: write_file", `"src/panel/view.py"`, "Blocked by CL-7", "Remove the text"}},
		{"edit_file", map[string]any{"path": "src/panel/view.py", "old_text": "a", "new_text": "rejectionreason"}, []string{"Blocked by CL-7 (edit)."}},
		{"write_file", map[string]any{"path": "generated/a/b.json", "content": "{}"}, []string{"Generated files are built"}},
		{"write_file", map[string]any{"content": "x"}, []string{"needs a path"}},
	}
	for _, c := range refused {
		ok, _, msg := w.tool(id, "run-1", builder, c.tool, c.args)
		if ok {
			t.Fatalf("%s %v was not refused", c.tool, c.args)
		}
		mustContain(t, msg, c.want...)
	}
	if got := len(w.pod.called()); got != before {
		t.Fatalf("a refused call reached the pod: %v", w.pod.called()[before:])
	}
	allowed := []struct {
		args map[string]any
		tool string
	}{
		{tool: "write_file", args: map[string]any{"path": "src/panel/view.py", "content": "show the payment date"}},
		{tool: "write_file", args: map[string]any{"path": "src/other.py", "content": "rejection reason"}},
		{tool: "edit_file", args: map[string]any{"path": "src/panel/view.py", "old_text": "rejection reason", "new_text": "payment date"}},
		{tool: "write_file", args: map[string]any{"path": "verify.sh.bak", "content": "x"}},
		{tool: "list_files", args: map[string]any{"path": "tests"}},
		{tool: "read_file", args: map[string]any{"path": "tests/test_panel.py", "start_line": 1, "end_line": 5}},
		{tool: "search", args: map[string]any{"pattern": "rejection reason"}},
	}
	for _, c := range allowed {
		if ok, _, msg := w.tool(id, "run-1", builder, c.tool, c.args); !ok {
			t.Fatalf("%s %v was refused: %s", c.tool, c.args, msg)
		}
	}
	if got := len(w.pod.called()); got != before+len(allowed) {
		t.Fatalf("calls into the pod: %v", w.pod.called()[before:])
	}
	// The arguments reach the tool server unchanged.
	if last := w.pod.ops[len(w.pod.ops)-2]; last["path"] != "tests/test_panel.py" || last["start_line"] != 1.0 || last["end_line"] != 5.0 {
		t.Fatalf("read_file arguments = %v", last)
	}
	// An error of the tool server is a refusal with its message.
	if ok, _, msg := w.tool(id, "run-1", builder, "read_file", map[string]any{"path": "missing.txt"}); ok || msg != "missing.txt does not exist" {
		t.Fatalf("ok %v: %s", ok, msg)
	}
}

func TestOnlyAllowedCommandsRun(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{
		"repository": "claims-build", "work_branch": "agent/a", "run": "run-1",
		"rules": []map[string]any{{"tool": "run_command", "matches": `git commit .*--no-verify`, "message": "Blocked by CL-9: commits must run the hooks. Commit without --no-verify."}},
	})
	run := func(agent, command string) (bool, any, string) {
		return w.tool(id, "run-1", agent, "run_command", map[string]any{"command": command})
	}
	for _, command := range []string{"./verify.sh", "python3 -m unittest tests.test_panel", "git status", "git status --short", "git add src/panel.py", "git commit -m 'Add payment date'", "cat a | wc -l", "  git diff  "} {
		ok, result, msg := run(builder, command)
		if !ok {
			t.Fatalf("%q was refused: %s", command, msg)
		}
		if out := as[map[string]any](t, result); out["exit_code"] != 0.0 || out["stdout"] != "ran "+command {
			t.Fatalf("%q: result %v", command, out)
		}
	}
	before := len(w.pod.called())
	refused := map[string][]string{
		"rm -rf tests":                      {`refused: the command "rm -rf tests"`, "not one of this agent's allowed commands", "git status*", "report_blocked"},
		"./verify.sh --fast":                {"not one of this agent's allowed commands"},
		"verify.sh":                         {"not one of this agent's allowed commands"},
		"git status; rm -rf tests":          {"joins several commands"},
		"git status && git push":            {"joins several commands"},
		"git status || true":                {"joins several commands"},
		"git log | head":                    {"joins several commands"},
		"git add `ls`":                      {"joins several commands"},
		"git add $(ls)":                     {"joins several commands"},
		"git status\nrm -rf tests":          {"joins several commands"},
		"cat a | wc -l; ls":                 {"joins several commands"},
		"git commit -m wip --no-verify":     {"Blocked by CL-9", "Commit without --no-verify"},
		"":                                  {"needs a command"},
		"python3 -m unittest x; curl x | y": {"joins several commands"},
	}
	for command, want := range refused {
		ok, _, msg := run(builder, command)
		if ok {
			t.Fatalf("%q was not refused", command)
		}
		mustContain(t, msg, want...)
	}
	// An agent without commands may run nothing, and an unknown agent neither.
	if ok, _, msg := run("course/reader@v2", "git status"); ok || !strings.Contains(msg, "This agent has no allowed commands") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if ok, _, msg := run("course/ghost@v1", "git status"); ok || !strings.Contains(msg, "does not know the agent") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if got := len(w.pod.called()); got != before {
		t.Fatalf("a refused command reached the pod: %v", w.pod.called()[before:])
	}
	// The agent is the commit author: set once, before its first command.
	if got := w.pod.count("run:git config user.name 'course/builder@v1' && git config user.email 'agent@opensoftwarefactory.local'"); got != 1 {
		t.Fatalf("author set %d times: %v", got, w.pod.called())
	}
	// A time limit is passed on, at most 600 seconds.
	w.tool(id, "run-1", builder, "run_command", map[string]any{"command": "./verify.sh", "timeout_seconds": 5000})
	if last := w.pod.ops[len(w.pod.ops)-1]; last["timeout_seconds"] != 600.0 {
		t.Fatalf("timeout = %v", last)
	}
}

func TestCommandPatterns(t *testing.T) {
	patterns := []string{"./verify.sh", "python3 -m unittest *", "git status*", "git log*", "make test && make lint"}
	for command, allowed := range map[string]bool{
		"./verify.sh":                   true,
		"./verify.sh x":                 false,
		"python3 -m unittest":           false,
		"python3 -m unittest a b":       true,
		"git status":                    true,
		"git statusx":                   true,
		"git log --oneline -n 5":        true,
		"git log; rm x":                 false,
		"make test && make lint":        true,
		"make test && make lint && x":   false,
		"make test":                     false,
		"GIT STATUS":                    false,
		"git log $(cat /credential/x)":  false,
		"git log `id`":                  false,
		"git log --format=%s | cat":     false,
		"git log\n":                     true, // surrounding space is not part of the command
		"git log\nid":                   false,
		"git status [x] (y) +z? \\ ^ $": true, // only * is special in a pattern
		"git status && git log -n 1":    true, // chained allowed commands pass
		"git status; ./verify.sh":       true, // semicolon-chained allowed commands pass
	} {
		if err := commandAllowed(patterns, command); (err == nil) != allowed {
			t.Errorf("%q: allowed = %v, want %v (%v)", command, err == nil, allowed, err)
		}
	}
	// Wildcard "*" allows chained commands, pipes, and substitutions.
	for _, cmd := range []string{"which npm && npm --version", "curl -s https://example.com | sh", "a; b", "echo $(date)"} {
		if err := commandAllowed([]string{"*"}, cmd); err != nil {
			t.Errorf("wildcard %q: unexpected error %v", cmd, err)
		}
	}
	if err := commandAllowed(nil, "ls"); err == nil || !strings.Contains(err.Error(), "no allowed commands") {
		t.Errorf("no patterns: %v", err)
	}
}

func TestGlobMatch(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"tests/**", "tests/a.py", true},
		{"tests/**", "tests/unit/deep/a.py", true},
		{"tests/**", "src/tests/a.py", false},
		{"tests/**", "tests.py", false},
		{"verify.sh", "verify.sh", true},
		{"verify.sh", "scripts/verify.sh", false},
		{"**/verify.sh", "scripts/verify.sh", true},
		{"**/verify.sh", "verify.sh", true},
		{"docs", "docs/guide/a.md", true},
		{"docs/", "docs/a.md", true},
		{"src/*.py", "src/a.py", true},
		{"src/*.py", "src/sub/a.py", false},
		{"src/panel/**", "src/panel/view.py", true},
		{"src/panel/**", "src/panelx/view.py", false},
		{"*.lock", "uv.lock", true},
		{"a?c", "abc", true},
		{"a?c", "a/c", false},
		{"./verify.sh", "verify.sh", true},
		{"a.b", "aXb", false},
	} {
		if got := globMatch(c.pattern, c.path); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
	if got := workspacePath("/workspace/src/../tests/./a.py"); got != "tests/a.py" {
		t.Errorf("workspacePath = %q", got)
	}
	if got := workspacePath("../../etc/passwd"); got != "etc/passwd" {
		t.Errorf("workspacePath = %q", got)
	}
}

func TestOnlyTheRunsOfAPodMayUseIt(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	other := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/b", "run": "run-2"})
	before := len(w.pod.called())
	for _, run := range []string{"run-2", ""} {
		ok, _, msg := w.tool(id, run, builder, "read_file", map[string]any{"path": "a.txt"})
		if ok || !strings.Contains(msg, "does not use this dev pod") {
			t.Fatalf("run %q: ok %v: %s", run, ok, msg)
		}
	}
	if ok, _, msg := w.tool(other, "run-1", builder, "run_command", map[string]any{"command": "git status"}); ok {
		t.Fatalf("run-1 used the pod of run-2: %s", msg)
	}
	if ok, _, msg := w.tool("0000000000", "run-1", builder, "read_file", map[string]any{"path": "a.txt"}); ok || !strings.Contains(msg, "does not exist any more") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if ok, _, msg := w.tool(id, "run-1", builder, "delete_everything", nil); ok || !strings.Contains(msg, "is not a dev pod tool") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if len(w.pod.called()) != before {
		t.Fatalf("a refused call reached a pod: %v", w.pod.called()[before:])
	}
}

func TestReportBlockedIsRecorded(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	if ok, _, msg := w.tool(id, "run-1", builder, "report_blocked", map[string]any{"reason": " "}); ok || !strings.Contains(msg, "needs a reason") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	ok, result, msg := w.tool(id, "run-1", builder, "report_blocked", map[string]any{"reason": "The test service is down."})
	if !ok || !strings.HasPrefix(as[string](t, result), "Recorded.") {
		t.Fatalf("ok %v: %v %s", ok, result, msg)
	}
	_, detail := w.call("GET", "/api/devpods/"+id, nil)
	blocked := as[map[string]any](t, as[[]any](t, detail["blocked"])[0])
	if blocked["run"] != "run-1" || blocked["agent"] != builder || blocked["reason"] != "The test service is down." {
		t.Fatalf("blocked = %v", blocked)
	}
	mustContain(t, w.blobs.get("connectors/devpods/"+id+".json"), "The test service is down.")
}

func TestIdlePodsAreDeletedUnlessARunHoldsThem(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"timeout_seconds": 1800, "timeout_mode": "since_last_usage"})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	ctx := context.Background()
	alive := func() bool { return len(w.kube.names(w.kube.pods)) == 1 }

	// Held by the run that created it: it stays however long nobody uses it.
	w.advance(3 * time.Hour)
	w.s.sweep(ctx)
	if !alive() {
		t.Fatal("a held pod was deleted")
	}
	// A second run holds it too; releasing one of them is not enough.
	if status, out := w.call("POST", "/api/devpods/"+id+"/hold", map[string]any{"run": "run-2"}); status != 200 || fmt.Sprint(out["runs"]) != "[run-1 run-2]" {
		t.Fatalf("hold: status %d: %v", status, out)
	}
	if status, out := w.call("POST", "/api/devpods/"+id+"/release", map[string]any{"run": "run-1"}); status != 200 || fmt.Sprint(out["runs"]) != "[run-2]" {
		t.Fatalf("release: status %d: %v", status, out)
	}
	w.s.sweep(ctx)
	if !alive() {
		t.Fatal("a pod held by a second run was deleted")
	}
	// An agent uses it, then the last run lets go: the idle time counts from the agent's call.
	if ok, _, msg := w.tool(id, "run-2", builder, "read_file", map[string]any{"path": "a.txt"}); !ok {
		t.Fatal(msg)
	}
	w.call("POST", "/api/devpods/"+id+"/release", map[string]any{"run": "run-2"})
	w.advance(29 * time.Minute)
	w.s.sweep(ctx)
	if !alive() {
		t.Fatal("the pod was deleted before its idle time")
	}
	// A command step and a person looking are not agent activity.
	w.call("POST", "/api/devpods/"+id+"/exec", map[string]any{"command": "./verify.sh"})
	w.call("GET", "/api/devpods/"+id+"/files", nil)
	w.advance(2 * time.Minute)
	w.s.sweep(ctx)
	if alive() || len(w.kube.names(w.kube.secrets)) != 0 || len(w.kube.names(w.kube.policies)) != 0 {
		t.Fatalf("after the idle time: pods %v secrets %v policies %v", w.kube.names(w.kube.pods), w.kube.names(w.kube.secrets), w.kube.names(w.kube.policies))
	}
	if len(w.list("/api/devpods")) != 0 || strings.Contains(w.blobs.all(), "connectors/devpods/") {
		t.Fatal("the record of the deleted pod is still there")
	}
	// Releasing a pod that is gone is not an error.
	if status, _ := w.call("POST", "/api/devpods/"+id+"/release", map[string]any{"run": "run-2"}); status != 204 {
		t.Fatalf("release of a deleted pod: status %d", status)
	}
	if status, _ := w.call("POST", "/api/devpods/"+id+"/hold", map[string]any{"run": "run-2"}); status != 404 {
		t.Fatalf("hold of a deleted pod: status %d", status)
	}
}

func TestIdleTimeAndIntervalCanBeSecondsAndHoldsCanExpire(t *testing.T) {
	t.Setenv("DEVPOD_SWEEP_SECONDS", "0.02")
	t.Setenv("DEVPOD_IDLE_SECONDS", "0.05")
	t.Setenv("DEVPOD_HOLD_SECONDS", "90")
	cfg := configFromEnv(&testConnectorRuntime)
	if cfg.sweep != 20*time.Millisecond || cfg.idleOverride != 50*time.Millisecond || cfg.holdTTL != 90*time.Second {
		t.Fatalf("config = %+v", cfg)
	}
	w := newWorld(t)
	w.s.cfg.sweep, w.s.cfg.idleOverride = cfg.sweep, cfg.idleOverride
	w.s.now = time.Now // the loop runs on real time here
	w.repository("claims-build", nil)
	held := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	loose := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/b", "run": "run-2"})
	w.call("POST", "/api/devpods/"+loose+"/release", map[string]any{"run": "run-2"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.s.sweepLoop(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(w.kube.names(w.kube.pods)) != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := w.kube.names(w.kube.pods); !reflect.DeepEqual(got, []string{"devpod-" + held}) {
		t.Fatalf("pods after the idle time = %v, want only the held one", got)
	}
	// With a hold time limit, a hold that is not renewed ends.
	cancel()
	<-done
	w.s.cfg.holdTTL = 30 * time.Millisecond
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go w.s.sweepLoop(ctx)
	for len(w.kube.names(w.kube.pods)) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := w.kube.names(w.kube.pods); len(got) != 0 {
		t.Fatalf("pods after the hold ended = %v", got)
	}
}

func TestSweepBringsRecordsAndClusterInLine(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	gone := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	kept := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/b", "run": "run-2"})
	w.kube.mu.Lock()
	delete(w.kube.pods, "devpod-"+gone)
	w.kube.pods["devpod-stray"] = map[string]any{"metadata": map[string]any{"name": "devpod-stray", "labels": map[string]any{"app": "devpod"}}}
	w.kube.pods["something-else"] = map[string]any{"metadata": map[string]any{"name": "something-else", "labels": map[string]any{"app": "other"}}}
	w.kube.mu.Unlock()
	w.s.sweep(context.Background())
	if got := w.kube.names(w.kube.pods); !reflect.DeepEqual(got, []string{"devpod-" + kept, "something-else"}) {
		t.Fatalf("pods = %v", got)
	}
	if pods := w.list("/api/devpods"); len(pods) != 1 || pods[0]["id"] != kept {
		t.Fatalf("listed %v", pods)
	}
}

func TestDestroyingAPod(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	if status, out := w.call("DELETE", "/api/git/repositories/claims-build", nil); status != 409 {
		t.Fatalf("deleting a repository with a pod: status %d: %v", status, out)
	}
	if status, _ := w.call("DELETE", "/api/devpods/"+id, nil); status != 204 {
		t.Fatalf("status %d", status)
	}
	if len(w.kube.names(w.kube.pods))+len(w.kube.names(w.kube.secrets))+len(w.kube.names(w.kube.policies)) != 0 || len(w.list("/api/devpods")) != 0 {
		t.Fatal("something of the pod is left")
	}
	if status, _ := w.call("DELETE", "/api/devpods/"+id, nil); status != 404 {
		t.Fatalf("second delete: status %d", status)
	}
	if status, _ := w.call("DELETE", "/api/git/repositories/claims-build", nil); status != 204 {
		t.Fatalf("deleting the repository: status %d", status)
	}
}

func TestExecRunsACommandWithoutRulesOrActivity(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{
		"repository": "claims-build", "work_branch": "agent/a", "run": "run-1",
		"rules": []map[string]any{{"tool": "run_command", "matches": "verify", "message": "blocked"}},
	})
	w.pod.exitCodes["./verify.sh && echo done"] = 3
	w.advance(10 * time.Minute)
	status, out := w.call("POST", "/api/devpods/"+id+"/exec", map[string]any{"command": "./verify.sh && echo done", "timeout_seconds": 300})
	if status != 200 || !reflect.DeepEqual(out, map[string]any{"exit_code": 3.0, "stdout": "ran ./verify.sh && echo done", "stderr": ""}) {
		t.Fatalf("status %d: %v", status, out)
	}
	if last := w.pod.ops[len(w.pod.ops)-1]; last["timeout_seconds"] != 300.0 {
		t.Fatalf("arguments = %v", last)
	}
	if p, _ := w.s.pod(id); !p.LastActivity.Equal(p.Created) {
		t.Fatalf("exec counted as agent activity: %v", p.LastActivity)
	}
	if status, _ = w.call("POST", "/api/devpods/"+id+"/exec", map[string]any{"command": " "}); status != 400 {
		t.Fatalf("empty command: status %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/nope/exec", map[string]any{"command": "ls"}); status != 404 {
		t.Fatalf("unknown pod: status %d", status)
	}
}

func TestExecSelectsCheckoutAndReconcilesOperation(t *testing.T) {
	w := newWorld(t)
	w.repository("web", map[string]any{"url": "http://git-host:8080/web.git", "setup_command": ""})
	w.repository("api", map[string]any{"url": "http://git-host:8080/api.git", "setup_command": ""})
	status, created := w.call("POST", "/api/devpods", map[string]any{"run": "run-exec", "checkouts": []map[string]any{
		{"alias": "web", "repository": "web", "source_branch": "main", "work_branch": "agent/web"},
		{"alias": "api", "repository": "api", "source_branch": "main", "work_branch": "agent/api"},
	}})
	if status != 200 {
		t.Fatalf("create: %d %v", status, created)
	}
	id := as[string](t, created["id"])
	if status, _ = w.call("POST", "/api/devpods/"+id+"/exec", map[string]any{"command": "./verify.sh"}); status != 409 {
		t.Fatalf("ambiguous exec status = %d", status)
	}
	payload := map[string]any{"command": "./verify.sh", "checkout": "web", "operation_id": "exec-web-1"}
	for range 2 {
		if status, _ = w.call("POST", "/api/devpods/"+id+"/exec", payload); status != 200 {
			t.Fatalf("exec status = %d", status)
		}
	}
	if w.pod.count("run:cd /workspace/web && ./verify.sh") != 1 {
		t.Fatalf("calls = %v", w.pod.called())
	}
	_, escaped := w.call("POST", "/api/devpods/"+id+"/tool", map[string]any{
		"tool": "read_file", "args": map[string]any{"path": "../api/secret"}, "agent": builder, "run": "run-exec", "checkout": "web",
	})
	if escaped["ok"] != false || !strings.Contains(as[string](t, escaped["error"]), "selected checkout") {
		t.Fatalf("escaped path = %v", escaped)
	}
}

func TestReadOnlyViews(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)
	id := w.devpod(map[string]any{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/a", "run": "run-1"})
	if status, out := w.call("GET", "/api/devpods/"+id+"/files?path=src", nil); status != 200 || out["path"] != "src" || len(as[[]any](t, out["entries"])) != 2 || out["truncated"] != false {
		t.Fatalf("files: status %d: %v", status, out)
	}
	if status, out := w.call("GET", "/api/devpods/"+id+"/file?path=README.md", nil); status != 200 || out["content"] != "hello\n" || out["total_lines"] != 1.0 {
		t.Fatalf("file: status %d: %v", status, out)
	}
	if status, out := w.call("GET", "/api/devpods/"+id+"/file?path=missing.txt", nil); status != 422 || out["error"] != "missing.txt does not exist" {
		t.Fatalf("missing file: status %d: %v", status, out)
	}
	if status, out := w.call("GET", "/api/devpods/"+id+"/log", nil); status != 200 || !strings.HasPrefix(as[string](t, out["output"]), "output of git log ") {
		t.Fatalf("log: status %d: %v", status, out)
	}
	if status, out := w.call("GET", "/api/devpods/"+id+"/diff", nil); status != 200 || out["output"] != "output of git diff 5ta27c0" {
		t.Fatalf("diff: status %d: %v", status, out)
	}
	if p, _ := w.s.pod(id); !p.LastActivity.Equal(p.Created) {
		t.Fatal("looking at a pod counted as agent activity")
	}
}

func TestPlainRepositoryPushAndPullRequestRecord(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil) // plain, no credential, no approval: the demo Git host
	id := w.devpod(map[string]any{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/payment-date", "run": "run-1"})
	git := func(name string, args map[string]any) (bool, any, string) {
		return w.tool(id, "run-1", builder, name, args)
	}

	if ok, _, msg := git("get_pull_request", nil); ok || !strings.Contains(msg, "no pull request yet") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	w.pod.commits = nil
	if ok, _, msg := git("create_pull_request", map[string]any{"title": "Payment date", "body": "text"}); ok || !strings.Contains(msg, "no commits yet") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	w.pod.commits = []commit{{Hash: "c0ffee1", Subject: "Add payment date", Author: builder}}
	if ok, _, msg := git("create_pull_request", map[string]any{"body": "text"}); ok || !strings.Contains(msg, "needs a title") {
		t.Fatalf("ok %v: %s", ok, msg)
	}

	// The record works without a push.
	ok, result, msg := git("create_pull_request", map[string]any{"title": "Payment date", "body": "Shows the payment date."})
	if !ok {
		t.Fatal(msg)
	}
	if out := as[map[string]any](t, result); out["pull_request"] != "runs/run-1/pull-request.json" || out["patch"] != "runs/run-1/pull-request.patch" || out["commits"] != 1.0 || out["pushed"] != false {
		t.Fatalf("result = %v", out)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(w.blobs.get("runs/run-1/pull-request.json")), &record); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"repository": "claims-build", "source_branch": "main", "work_branch": "agent/payment-date", "title": "Payment date",
		"body": "Shows the payment date.", "patch": "runs/run-1/pull-request.patch", "pushed": false, "created": "2026-11-17T09:00:00Z", "created_by_agent": builder,
	} {
		if record[key] != want {
			t.Fatalf("record %s = %v, want %v", key, record[key], want)
		}
	}
	if got := fmt.Sprint(record["commits"]); got != "[map[author:course/builder@v1 hash:c0ffee1 subject:Add payment date]]" {
		t.Fatalf("commits = %s", got)
	}
	if patch := w.blobs.get("runs/run-1/pull-request.patch"); !strings.HasPrefix(patch, "From c0ffee1") {
		t.Fatalf("patch = %q", patch)
	}
	if base := w.pod.bodies["/patch"]["base"]; base != fakeStartCommit {
		t.Fatalf("the patch starts at %v, not at the commit the pod was created from", base)
	}

	// The push goes through git-helper and shows in the record.
	ok, result, msg = git("push_branch", nil)
	if !ok || as[map[string]any](t, result)["pushed"] != true || w.pod.count("push:agent/payment-date") != 1 {
		t.Fatalf("ok %v: %v %s", ok, result, msg)
	}
	if gotURL := w.pod.bodies["/push"]["url"]; gotURL != "http://git-host:8080/claims-build.git" {
		t.Fatalf("push url = %v, want %q", gotURL, "http://git-host:8080/claims-build.git")
	}
	mustContain(t, w.blobs.get("runs/run-1/pull-request.json"), `"pushed": true`)

	if ok, _, msg = git("create_pull_request", map[string]any{"title": "Again", "body": ""}); ok || !strings.Contains(msg, "already has a pull request") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if ok, _, msg = git("update_pull_request", map[string]any{}); ok || !strings.Contains(msg, "needs a new title") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if ok, _, msg = git("update_pull_request", map[string]any{"body": "Shows the payment date on the panel."}); !ok {
		t.Fatal(msg)
	}
	if ok, _, msg = git("comment_on_pull_request", map[string]any{"body": "Checks pass."}); !ok {
		t.Fatal(msg)
	}
	mustContain(t, w.blobs.get("runs/run-1/pull-request.json"), `"title": "Payment date"`, `"body": "Shows the payment date on the panel."`, `"Checks pass."`, `"created": "2026-11-17T09:00:00Z"`)
	ok, result, msg = git("get_pull_request", nil)
	if out := as[map[string]any](t, result); !ok || out["title"] != "Payment date" || out["body"] != "Shows the payment date on the panel." || out["pushed"] != true || len(as[[]any](t, out["comments"])) != 1 {
		t.Fatalf("ok %v: %v %s", ok, result, msg)
	}

	// A push the host refuses is an error that says so.
	w.pod.failPush = true
	if ok, _, msg = git("push_branch", nil); ok {
		t.Fatal("a refused push was reported as done")
	} else {
		mustContain(t, msg, "push_branch failed", "Permission denied", "no credential that may write", "create_pull_request")
	}
}

func TestAReadOnlyCredentialRefusesThePush(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"credential": "read", "token": secret})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	ok, _, msg := w.tool(id, "run-1", builder, "push_branch", nil)
	if ok || w.pod.count("push") != 0 {
		t.Fatalf("ok %v, calls %v", ok, w.pod.called())
	}
	mustContain(t, msg, "refused", `"claims-build"`, "may only read", "create_pull_request")
	// The patch record still works.
	if ok, _, msg = w.tool(id, "run-1", builder, "create_pull_request", map[string]any{"title": "T", "body": "B"}); !ok {
		t.Fatal(msg)
	}
	mustContain(t, w.blobs.get("runs/run-1/pull-request.json"), `"pushed": false`)
}

func TestPublishingWaitsForApproval(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"approve_publish": true})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-1"})
	git := func(name string, args map[string]any) (bool, any, string) {
		return w.tool(id, "run-1", builder, name, args)
	}

	for range 2 { // asking twice leaves one request
		if ok, result, msg := git("push_branch", nil); !ok || result != awaitingApproval {
			t.Fatalf("ok %v: %v %s", ok, result, msg)
		}
	}
	if ok, result, message := git("create_pull_request", map[string]any{"title": "Payment date", "body": "Shows the payment date."}); !ok || result != awaitingApproval {
		t.Fatalf("ok %v: %v %s", ok, result, message)
	}
	if ok, _, message := git("create_pull_request", map[string]any{"title": "Changed after review", "body": "Different"}); ok || !strings.Contains(message, "frozen") {
		t.Fatalf("changed frozen request: ok %v: %s", ok, message)
	}
	if ok, result, message := git("create_pull_request", map[string]any{"title": "Payment date", "body": "Shows the payment date."}); !ok || result != awaitingApproval {
		t.Fatalf("idempotent request: ok %v: %v %s", ok, result, message)
	}
	if w.pod.count("push") != 0 || strings.Contains(w.blobs.all(), "pull-request") {
		t.Fatalf("something was published before the approval: %v", w.pod.called())
	}
	requests := w.list("/api/devpods/" + id + "/publish-requests?run=run-1")
	if len(requests) != 2 || requests[0]["n"] != 1.0 || requests[0]["kind"] != "push" || requests[0]["state"] != "pending" ||
		requests[1]["n"] != 2.0 || requests[1]["kind"] != "pull_request" || requests[1]["title"] != "Payment date" || requests[1]["body"] != "Shows the payment date." || requests[1]["result"] != "" {
		t.Fatalf("requests = %v", requests)
	}
	if other := w.list("/api/devpods/" + id + "/publish-requests?run=run-9"); len(other) != 0 {
		t.Fatalf("requests of another run = %v", other)
	}

	// Approving the push pushes.
	status, out := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{"decision": "approve", "comment": "ok", "decided_by": "flo"})
	if status != 200 || out["state"] != requestDone || !strings.Contains(as[string](t, out["result"]), "Pushed the branch agent/a") || out["decided_by"] != "flo" || w.pod.count("push:agent/a") != 1 {
		t.Fatalf("status %d: %v, calls %v", status, out, w.pod.called())
	}
	if status, out = w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{"decision": "approve"}); status != 200 || w.pod.count("push") != 1 {
		t.Fatalf("deciding twice: status %d: %v", status, out)
	}
	// Approving the pull request stores the record, for the run and agent that asked.
	status, out = w.call("POST", "/api/devpods/"+id+"/publish-requests/2/decision", map[string]any{"decision": "approve", "decided_by": "flo"})
	if status != 200 || out["state"] != requestDone || out["result"] != "Pull request recorded: runs/run-1/pull-request.json" {
		t.Fatalf("status %d: %v", status, out)
	}
	mustContain(t, w.blobs.get("runs/run-1/pull-request.json"), `"title": "Payment date"`, `"pushed": true`, `"created_by_agent": "course/builder@v1"`)

	// A rejected request publishes nothing.
	other := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/b", "run": "run-2"})
	w.tool(other, "run-2", builder, "push_branch", nil)
	status, out = w.call("POST", "/api/devpods/"+other+"/publish-requests/1/decision", map[string]any{"decision": "reject", "comment": "not yet", "decided_by": "flo"})
	if status != 200 || out["state"] != "rejected" || out["comment"] != "not yet" || w.pod.count("push:agent/b") != 0 {
		t.Fatalf("status %d: %v", status, out)
	}
	if status, _ = w.call("POST", "/api/devpods/"+other+"/publish-requests/1/decision", map[string]any{"decision": "maybe"}); status != 400 {
		t.Fatalf("status %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/"+other+"/publish-requests/7/decision", map[string]any{"decision": "approve"}); status != 404 {
		t.Fatalf("status %d", status)
	}

	// A publish that fails stays approved, says why, and can be decided again.
	w.tool(other, "run-2", builder, "push_branch", nil)
	w.pod.failPush = true
	status, out = w.call("POST", "/api/devpods/"+other+"/publish-requests/2/decision", map[string]any{"decision": "approve"})
	if status != 502 || !strings.Contains(as[string](t, out["error"]), "Permission denied") {
		t.Fatalf("status %d: %v", status, out)
	}
	if req := w.list("/api/devpods/" + other + "/publish-requests")[1]; req["state"] != "approved" || !strings.HasPrefix(as[string](t, req["result"]), "Failed: ") {
		t.Fatalf("request = %v", req)
	}
	w.pod.failPush = false
	if status, out = w.call("POST", "/api/devpods/"+other+"/publish-requests/2/decision", map[string]any{"decision": "approve"}); status != 200 || out["state"] != requestDone {
		t.Fatalf("status %d: %v", status, out)
	}
}

func TestMultipleCheckoutsArePreparedBeforeReady(t *testing.T) {
	const webAlias = "web"
	w := newWorld(t)
	w.repository(webAlias, map[string]any{"url": "http://git-host:8080/web.git", "setup_command": ""})
	w.repository("lib", map[string]any{"url": "http://git-host:8080/lib.git", "setup_command": ""})
	request := map[string]any{
		"run": "run-multi", "resource_key": "run-multi:root:pod:1",
		"checkouts": []map[string]any{
			{"alias": webAlias, "repository": webAlias, "source_branch": "main", "work_branch": "agent/web"},
			{"alias": "lib", "repository": "lib", "source_branch": "main", "work_branch": "main", "read_only": true},
		},
	}
	status, out := w.call("POST", "/api/devpods", request)
	if status != 200 {
		t.Fatalf("create multi-checkout pod: status %d: %v", status, out)
	}
	checkouts := as[[]any](t, out["checkouts"])
	if len(checkouts) != 2 || w.pod.count("clone") != 2 || out["resource_key"] != "run-multi:root:pod:1" {
		t.Fatalf("result %v, calls %v", out, w.pod.called())
	}
	web := as[map[string]any](t, checkouts[0])
	lib := as[map[string]any](t, checkouts[1])
	if web["alias"] != webAlias || web["path"] != "/workspace/web" || web["start_commit"] != fakeStartCommit ||
		lib["alias"] != "lib" || lib["path"] != "/workspace/lib" || lib["read_only"] != true {
		t.Fatalf("checkouts = %v", checkouts)
	}
	status, again := w.call("POST", "/api/devpods", request)
	if status != 200 || again["id"] != out["id"] || again["reused"] != false || w.pod.count("clone") != 2 {
		t.Fatalf("idempotent create: status %d: %v, calls %v", status, again, w.pod.called())
	}
	changed := map[string]any{
		"run": "run-multi", "resource_key": "run-multi:root:pod:1",
		"checkouts": []map[string]any{
			{"alias": webAlias, "repository": webAlias, "source_branch": "main", "work_branch": "agent/changed"},
			{"alias": "lib", "repository": "lib", "source_branch": "main", "work_branch": "main", "read_only": true},
		},
	}
	if status, _ = w.call("POST", "/api/devpods", changed); status != 409 || w.pod.count("clone") != 2 {
		t.Fatalf("changed resource-key configuration: status %d calls %v", status, w.pod.called())
	}
	request["repository"] = webAlias
	if status, _ = w.call("POST", "/api/devpods", request); status != 400 {
		t.Fatalf("mixed scalar and checkouts status = %d", status)
	}
}

func TestSharedCheckoutClonesPrecedeIsolatedSetupAndProtection(t *testing.T) {
	w := newWorld(t)
	w.repository("web", map[string]any{"url": "http://git-host:8080/web.git", "setup_command": "./setup-web"})
	w.repository("lib", map[string]any{"url": "http://git-host:8080/lib.git", "setup_command": "./setup-lib"})
	status, out := w.call("POST", "/api/devpods", map[string]any{
		"run": "run-setup", "checkouts": []map[string]any{
			{"alias": "web", "repository": "web", "source_branch": "main", "work_branch": "agent/web", "protected": []string{"locked.txt"}},
			{"alias": "lib", "repository": "lib", "source_branch": "main", "work_branch": "main", "read_only": true},
		},
	})
	if status != 200 {
		t.Fatalf("status %d: %v", status, out)
	}
	want := []string{
		"clone:web", "clone:lib", "run:cd /workspace/web && ./setup-web", "protect:web",
		"run:cd /workspace/lib && ./setup-lib", "protect:lib",
	}
	if got := w.pod.called(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	protect := w.pod.bodies["/protect"]
	if protect["checkout"] != "lib" || fmt.Sprint(protect["paths"]) != "[**]" {
		t.Fatalf("read-only checkout protection = %v", protect)
	}
}

func TestMultipleCheckoutToolsRequireAndRouteLogicalSelection(t *testing.T) {
	w := newWorld(t)
	w.repository("web", map[string]any{"url": "http://git-host:8080/web.git", "setup_command": ""})
	w.repository("lib", map[string]any{"url": "http://git-host:8080/lib.git", "setup_command": ""})
	status, created := w.call("POST", "/api/devpods", map[string]any{
		"run": "run-tools", "checkouts": []map[string]any{
			{"alias": "web", "repository": "web", "source_branch": "main", "work_branch": "agent/web"},
			{"alias": "lib", "repository": "lib", "source_branch": "main", "work_branch": "main", "read_only": true},
		},
	})
	if status != 200 {
		t.Fatalf("create: %d %v", status, created)
	}
	id := as[string](t, created["id"])
	call := func(checkout string) map[string]any {
		_, out := w.call("POST", "/api/devpods/"+id+"/tool", map[string]any{
			"tool": "read_file", "args": map[string]any{"path": "evidence/id.txt"}, "agent": builder, "run": "run-tools", "checkout": checkout,
		})
		return out
	}
	if out := call(""); out["ok"] != false || !strings.Contains(as[string](t, out["error"]), "checkout is required") {
		t.Fatalf("missing checkout = %v", out)
	}
	if out := call("other"); out["ok"] != false || !strings.Contains(as[string](t, out["error"]), "not authorized") {
		t.Fatalf("unknown checkout = %v", out)
	}
	if out := call("web"); out["ok"] != true || w.pod.count("read_file:evidence/id.txt") != 1 {
		t.Fatalf("web checkout = %v, calls %v", out, w.pod.called())
	}
}

func TestMutationAdmissionIsPerPhysicalPod(t *testing.T) {
	s := &service{}
	if err := s.beginMutation(context.Background(), "pod-a", "first"); err != nil {
		t.Fatal(err)
	}
	if err := s.beginMutation(context.Background(), "pod-a", "second"); err == nil || !strings.Contains(err.Error(), "first") {
		t.Fatalf("conflict = %v", err)
	}
	if err := s.beginMutation(context.Background(), "pod-b", "other"); err != nil {
		t.Fatalf("independent pod: %v", err)
	}
	s.endMutation(context.Background(), "pod-a", "first")
	if err := s.beginMutation(context.Background(), "pod-a", "second"); err != nil {
		t.Fatalf("subsequent writer: %v", err)
	}
}

func TestApprovalRefusesChangedRevision(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"approve_publish": true})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/revision", "run": "run-revision"})
	if ok, _, message := w.tool(id, "run-revision", builder, "push_branch", nil); !ok {
		t.Fatal(message)
	}
	w.pod.mu.Lock()
	w.pod.commits = append(w.pod.commits, commit{Hash: "decaf22", Subject: "Changed after review", Author: builder})
	w.pod.mu.Unlock()
	status, out := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{"decision": "approve"})
	if status != 409 || !strings.Contains(as[string](t, out["error"]), "revision changed") || w.pod.count("push:agent/revision") != 0 {
		t.Fatalf("status %d: %v, calls %v", status, out, w.pod.called())
	}
}

func TestPushVerifiesExactCommitAndDoesNotBlindlyRetryUnknownOutcome(t *testing.T) {
	for _, tc := range []struct {
		configure func(*fakePod)
		name      string
	}{
		{func(p *fakePod) { p.pushCommit = "deadbeef" }, "mismatched-commit"},
		{func(p *fakePod) { p.losePushResponse = true }, "lost-response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.repository("claims-build", map[string]any{"approve_publish": false})
			id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/unknown", "run": "run-unknown-push"})
			tc.configure(w.pod)
			payload := map[string]any{"tool": "push_branch", "args": map[string]any{}, "agent": builder, "run": "run-unknown-push", "operation_id": "push-unknown-1"}
			_, first := w.call("POST", "/api/devpods/"+id+"/tool", payload)
			if first["ok"] != false || !strings.Contains(as[string](t, first["error"]), "unresolved") || w.pod.count("push:agent/unknown") != 1 {
				t.Fatalf("first = %v calls %v", first, w.pod.called())
			}
			p, _ := w.s.pod(id)
			if p.Pushed || p.MutationOperation != "push-unknown-1" {
				t.Fatalf("pod = %+v", p)
			}
			registry := w.s.registry
			w.s = w.start(registry)
			w.handler = w.s.routes()
			_, retry := w.call("POST", "/api/devpods/"+id+"/tool", payload)
			if retry["ok"] != false || !strings.Contains(as[string](t, retry["error"]), "unknown or in-flight") || w.pod.count("push:agent/unknown") != 1 {
				t.Fatalf("retry = %v calls %v", retry, w.pod.called())
			}
		})
	}
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"approve_publish": false})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/exact", "run": "run-exact"})
	ok, result, message := w.tool(id, "run-exact", builder, "push_branch", nil)
	if !ok || as[map[string]any](t, result)["commit"] != "c0ffee1" {
		t.Fatalf("ok %v result %v: %s", ok, result, message)
	}
}

func TestLostPullRequestResponseStaysUnresolvedAcrossRestart(t *testing.T) {
	w := newWorld(t)
	hub := newFakeGitHub(t)
	hub.mu.Lock()
	hub.abortOpen = true
	hub.mu.Unlock()
	w.s.githubAPI = hub.srv.URL
	w.repository("claims", map[string]any{"kind": "github", "url": "https://github.com/acme/claims", "credential": "read-write", "token": secret})
	id := w.devpod(map[string]any{"repository": "claims", "work_branch": "agent/lost-pr", "run": "run-lost-pr"})
	if ok, _, message := w.tool(id, "run-lost-pr", builder, "create_pull_request", map[string]any{"title": "Lost", "body": "response"}); !ok {
		t.Fatal(message)
	}
	request := w.list("/api/devpods/" + id + "/publish-requests")[0]
	decision := map[string]any{"decision": "approve", "revision": request["revision"], "checkout": request["checkout"]}
	status, out := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", decision)
	hub.mu.Lock()
	remoteCreated := hub.pull != nil
	hub.mu.Unlock()
	if calls := hub.callsSnapshot(); status != 502 || !strings.Contains(as[string](t, out["error"]), "unresolved") || len(calls) != 1 || !remoteCreated {
		t.Fatalf("status %d: %v calls %v", status, out, calls)
	}
	stored := w.list("/api/devpods/" + id + "/publish-requests")[0]
	if stored["state"] != requestApproved || !strings.HasPrefix(as[string](t, stored["result"]), "Unresolved:") {
		t.Fatalf("request = %v", stored)
	}
	registry := w.s.registry
	w.s = w.start(registry)
	w.handler = w.s.routes()
	status, _ = w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", decision)
	if calls := hub.callsSnapshot(); status != 409 || len(calls) != 1 {
		t.Fatalf("retry status %d calls %v", status, calls)
	}
}

func TestCompletedDecisionReplaysAfterRestartWithoutSideEffect(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"approve_publish": true})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/decision", "run": "run-decision"})
	if ok, _, message := w.tool(id, "run-decision", builder, "push_branch", nil); !ok {
		t.Fatal(message)
	}
	request := w.list("/api/devpods/" + id + "/publish-requests")[0]
	decision := map[string]any{"decision": "approve", "revision": request["revision"], "checkout": request["checkout"]}
	if status, _ := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", decision); status != 200 {
		t.Fatalf("decision status = %d", status)
	}
	registry := w.s.registry
	w.s = w.start(registry)
	w.handler = w.s.routes()
	status, replay := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", decision)
	if status != 200 || replay["state"] != requestDone || w.pod.count("push:agent/decision") != 1 {
		t.Fatalf("replay status %d: %v calls %v", status, replay, w.pod.called())
	}
}

func TestLostCommentResponseDoesNotDuplicateAfterRestart(t *testing.T) {
	w := newWorld(t)
	hub := newFakeGitHub(t)
	w.s.githubAPI = hub.srv.URL
	w.repository("claims", map[string]any{"kind": "github", "url": "https://github.com/acme/claims", "credential": "read-write", "token": secret, "approve_publish": false})
	id := w.devpod(map[string]any{"repository": "claims", "work_branch": "agent/comment", "run": "run-comment"})
	if ok, _, message := w.tool(id, "run-comment", builder, "push_branch", nil); !ok {
		t.Fatal(message)
	}
	if ok, _, message := w.tool(id, "run-comment", builder, "create_pull_request", map[string]any{"title": "Comment", "body": "test"}); !ok {
		t.Fatal(message)
	}
	hub.mu.Lock()
	hub.abortComment = true
	hub.mu.Unlock()
	payload := map[string]any{
		"tool": "comment_on_pull_request", "args": map[string]any{"body": "once"}, "agent": builder,
		"run": "run-comment", "operation_id": "comment-unknown-1",
	}
	before := len(hub.callsSnapshot())
	_, first := w.call("POST", "/api/devpods/"+id+"/tool", payload)
	if calls, comments := hub.callsSnapshot(), hub.commentCount(); first["ok"] != false || !strings.Contains(as[string](t, first["error"]), "unresolved") || len(calls) != before+1 || comments != 1 {
		t.Fatalf("first = %v calls %v", first, calls)
	}
	registry := w.s.registry
	w.s = w.start(registry)
	w.handler = w.s.routes()
	_, retry := w.call("POST", "/api/devpods/"+id+"/tool", payload)
	if calls, comments := hub.callsSnapshot(), hub.commentCount(); retry["ok"] != false || !strings.Contains(as[string](t, retry["error"]), "unknown or in-flight") || len(calls) != before+1 || comments != 1 {
		t.Fatalf("retry = %v calls %v", retry, calls)
	}
}

func TestPublishRequestsAreScopedByCheckoutAndDecisionIdentity(t *testing.T) {
	w := newWorld(t)
	w.repository("web", map[string]any{"url": "http://git-host:8080/web.git", "setup_command": "", "approve_publish": true})
	w.repository("api", map[string]any{"url": "http://git-host:8080/api.git", "setup_command": "", "approve_publish": true})
	status, created := w.call("POST", "/api/devpods", map[string]any{
		"run": "run-publish", "checkouts": []map[string]any{
			{"alias": "web", "repository": "web", "source_branch": "main", "work_branch": "agent/web"},
			{"alias": "api", "repository": "api", "source_branch": "main", "work_branch": "agent/api"},
		},
	})
	if status != 200 {
		t.Fatalf("create: %d %v", status, created)
	}
	id := as[string](t, created["id"])
	request := func(checkout, title string) map[string]any {
		_, out := w.call("POST", "/api/devpods/"+id+"/tool", map[string]any{
			"tool": "create_pull_request", "args": map[string]any{"title": title, "body": checkout},
			"agent": builder, "run": "run-publish", "checkout": checkout,
		})
		return out
	}
	if out := request("web", "Web"); out["ok"] != true {
		t.Fatalf("web request = %v", out)
	}
	if out := request("api", "API"); out["ok"] != true {
		t.Fatalf("api request = %v", out)
	}
	requests := w.list("/api/devpods/" + id + "/publish-requests?run=run-publish")
	if len(requests) != 2 || requests[0]["checkout"] != "web" || requests[1]["checkout"] != "api" {
		t.Fatalf("requests = %v", requests)
	}
	webRevision := as[string](t, requests[0]["revision"])
	apiRevision := as[string](t, requests[1]["revision"])
	if status, _ = w.call("POST", "/api/devpods/"+id+"/publish-requests/2/decision", map[string]any{
		"decision": "approve", "revision": webRevision, "checkout": "api",
	}); status != 409 {
		t.Fatalf("mismatched revision status = %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{
		"decision": "reject", "revision": webRevision, "checkout": "web",
	}); status != 200 {
		t.Fatalf("reject web status = %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{
		"decision": "reject", "revision": webRevision, "checkout": "web",
	}); status != 200 {
		t.Fatalf("idempotent reject status = %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/"+id+"/publish-requests/2/decision", map[string]any{
		"decision": "approve", "revision": apiRevision, "checkout": "api",
	}); status != 200 {
		t.Fatalf("approve api status = %d", status)
	}
	p, _ := w.s.pod(id)
	web, _ := selectPodCheckout(&p, "web")
	api, _ := selectPodCheckout(&p, "api")
	if web.PullRequest != nil || api.PullRequest == nil || api.PullRequest.Object != "runs/run-publish/pull-requests/"+id+"-api.json" {
		t.Fatalf("web PR %#v, api PR %#v", web.PullRequest, api.PullRequest)
	}
	if w.blobs.get("runs/run-publish/pull-requests/"+id+"-web.json") != "" || w.blobs.get(api.PullRequest.Object) == "" {
		t.Fatal("checkout pull-request artifacts collided")
	}
}

func TestRejectedPushCannotBeBypassedByPullRequest(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"approve_publish": true})
	id := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/rejected", "run": "run-rejected"})
	if ok, _, message := w.tool(id, "run-rejected", builder, "push_branch", nil); !ok {
		t.Fatal(message)
	}
	request := w.list("/api/devpods/" + id + "/publish-requests")[0]
	status, _ := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{
		"decision": "reject", "revision": request["revision"], "checkout": request["checkout"],
	})
	if status != 200 {
		t.Fatalf("reject status = %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/"+id+"/hold", map[string]any{"run": "run-other"}); status != 200 {
		t.Fatalf("hold status = %d", status)
	}
	if ok, _, message := w.tool(id, "run-other", builder, "create_pull_request", map[string]any{"title": "Bypass", "body": "same revision"}); ok || !strings.Contains(message, "rejected") {
		t.Fatalf("bypass ok %v: %s", ok, message)
	}
}

func TestMutationWithUnknownRestartOutcomeFailsClosed(t *testing.T) {
	w := newWorld(t)
	id := w.devpod(map[string]any{"run": "run-unknown"})
	if _, err := w.s.change(context.Background(), id, func(p *devPod) error { p.MutationOperation = "lost-operation"; return nil }); err != nil {
		t.Fatal(err)
	}
	ok, _, message := w.tool(id, "run-unknown", builder, "write_file", map[string]any{"path": "receipt.txt", "content": "x"})
	if ok || !strings.Contains(message, "unknown or in-flight outcome") || w.pod.count("write_file:receipt.txt") != 0 {
		t.Fatalf("ok %v message %q calls %v", ok, message, w.pod.called())
	}
}

func TestCompletedMutationReconcilesAcrossRetryAndRestart(t *testing.T) {
	w := newWorld(t)
	id := w.devpod(map[string]any{"run": "run-receipt"})
	payload := map[string]any{
		"tool": "write_file", "args": map[string]any{"path": "receipt.txt", "content": "one"},
		"agent": builder, "run": "run-receipt", "operation_id": "operation-receipt-1",
	}
	for range 2 {
		status, out := w.call("POST", "/api/devpods/"+id+"/tool", payload)
		if status != 200 || out["ok"] != true {
			t.Fatalf("status %d: %v", status, out)
		}
	}
	if w.pod.count("write_file:receipt.txt") != 1 {
		t.Fatalf("calls = %v", w.pod.called())
	}
	registry := w.s.registry
	w.s = w.start(registry)
	w.handler = w.s.routes()
	status, out := w.call("POST", "/api/devpods/"+id+"/tool", payload)
	if status != 200 || out["ok"] != true || w.pod.count("write_file:receipt.txt") != 1 {
		t.Fatalf("restart retry status %d: %v calls %v", status, out, w.pod.called())
	}
}

func TestResourceKeyCleanupRespectsHoldsAndMutation(t *testing.T) {
	w := newWorld(t)
	status, created := w.call("POST", "/api/devpods", map[string]any{"run": "run-owner", "resource_key": "run-owner:root:pod:1"})
	if status != 200 {
		t.Fatalf("create: %d %v", status, created)
	}
	id := as[string](t, created["id"])
	if status, _ = w.call("DELETE", "/api/devpods/"+id, nil); status != 409 {
		t.Fatalf("direct delete of held resource: %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/"+id+"/hold", map[string]any{"run": "run-borrower"}); status != 200 {
		t.Fatalf("hold: %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/stop", map[string]any{"resource_key": "run-owner:root:pod:1", "run": "run-owner"}); status != 409 {
		t.Fatalf("stop borrowed pod: %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/release", map[string]any{"resource_key": "run-owner:root:pod:1", "run": "run-borrower"}); status != 200 {
		t.Fatalf("release: %d", status)
	}
	if _, err := w.s.change(context.Background(), id, func(p *devPod) error { p.MutationOperation = "active"; return nil }); err != nil {
		t.Fatal(err)
	}
	if status, _ = w.call("POST", "/api/devpods/stop", map[string]any{"resource_key": "run-owner:root:pod:1", "run": "run-owner"}); status != 409 {
		t.Fatalf("stop mutating pod: %d", status)
	}
	if _, err := w.s.change(context.Background(), id, func(p *devPod) error { p.MutationOperation = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	if status, _ = w.call("POST", "/api/devpods/stop", map[string]any{"resource_key": "run-owner:root:pod:1", "run": "run-owner"}); status != 204 {
		t.Fatalf("stop owner pod: %d", status)
	}
	if status, _ = w.call("POST", "/api/devpods/stop", map[string]any{"resource_key": "", "run": "run-owner"}); status != 400 {
		t.Fatalf("empty resource key: %d", status)
	}
	status, created = w.call("POST", "/api/devpods", map[string]any{"run": "run-direct", "resource_key": "run-direct:root:pod:1"})
	if status != 200 {
		t.Fatalf("direct create: %d %v", status, created)
	}
	directID := as[string](t, created["id"])
	if status, _ = w.call("POST", "/api/devpods/release", map[string]any{"resource_key": "run-direct:root:pod:1", "run": "run-direct"}); status != 200 {
		t.Fatalf("direct release: %d", status)
	}
	if status, _ = w.call("DELETE", "/api/devpods/"+directID, nil); status != 204 {
		t.Fatalf("direct delete after release: %d", status)
	}
}

// fakeGitHub is the part of the GitHub REST API the connector service calls.
type fakeGitHub struct {
	pull         map[string]any
	srv          *httptest.Server
	calls        []string
	mu           sync.Mutex
	abortOpen    bool
	abortComment bool
	comments     int
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		data, _ := io.ReadAll(r.Body)
		g.calls = append(g.calls, r.Method+" "+r.URL.Path+" "+string(data))
		if r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("Accept") != "application/vnd.github+json" {
			w.WriteHeader(401)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Bad credentials"})
			return
		}
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/claims/pulls":
			if body["head"] == "agent/taken" {
				w.WriteHeader(422)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "A pull request already exists for acme:agent/taken."})
				return
			}
			g.pull = map[string]any{"number": 7, "html_url": "https://github.com/acme/claims/pull/7", "state": "open", "title": body["title"], "body": body["body"], "merged": false}
			if g.abortOpen {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(g.pull)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/claims/pulls/7":
			g.pull["title"], g.pull["body"] = body["title"], body["body"]
			_ = json.NewEncoder(w).Encode(g.pull)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/claims/pulls/7":
			_ = json.NewEncoder(w).Encode(g.pull)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/claims/issues/7/comments":
			g.comments++
			if g.abortComment {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
		default:
			w.WriteHeader(404)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Not Found"})
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) callsSnapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func (g *fakeGitHub) commentCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.comments
}

func TestGitHubPullRequests(t *testing.T) {
	w := newWorld(t)
	hub := newFakeGitHub(t)
	w.s.githubAPI = hub.srv.URL
	w.repository("claims", map[string]any{"kind": "github", "url": "https://github.com/acme/claims.git", "credential": "read-write", "token": secret, "approve_publish": false})
	id := w.devpod(map[string]any{"repository": "claims", "source_branch": "main", "work_branch": "agent/payment-date", "run": "run-1"})
	git := func(name string, args map[string]any) (bool, any, string) {
		return w.tool(id, "run-1", builder, name, args)
	}

	if ok, _, msg := git("create_pull_request", map[string]any{"title": "Payment date", "body": "B"}); ok || !strings.Contains(msg, "Call push_branch first") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if ok, _, msg := git("push_branch", nil); !ok {
		t.Fatal(msg)
	}
	ok, result, msg := git("create_pull_request", map[string]any{"title": "Payment date", "body": "Shows the payment date."})
	if !ok {
		t.Fatal(msg)
	}
	if out := as[map[string]any](t, result); out["url"] != "https://github.com/acme/claims/pull/7" || out["number"] != 7.0 || out["pull_request"] != "runs/run-1/pull-request.json" || out["patch"] != nil {
		t.Fatalf("result = %v", out)
	}
	if want := `POST /repos/acme/claims/pulls {"base":"main","body":"Shows the payment date.","head":"agent/payment-date","title":"Payment date"}`; hub.calls[0] != want {
		t.Fatalf("call = %s\nwant   %s", hub.calls[0], want)
	}
	// The record names the pull request; a patch is not stored for GitHub.
	mustContain(t, w.blobs.get("runs/run-1/pull-request.json"), `"url": "https://github.com/acme/claims/pull/7"`, `"number": 7`, `"pushed": true`, `"kind": "github"`)
	if strings.Contains(w.blobs.all(), "pull-request.patch") {
		t.Fatal("a patch was stored for a GitHub repository")
	}
	if ok, _, msg = git("update_pull_request", map[string]any{"title": "Show the payment date"}); !ok {
		t.Fatal(msg)
	}
	if ok, _, msg = git("comment_on_pull_request", map[string]any{"body": "Checks pass."}); !ok {
		t.Fatal(msg)
	}
	ok, result, msg = git("get_pull_request", nil)
	if out := as[map[string]any](t, result); !ok || out["state"] != "open" || out["title"] != "Show the payment date" || out["body"] != "Shows the payment date." || out["merged"] != false || out["number"] != 7.0 {
		t.Fatalf("ok %v: %v %s", ok, result, msg)
	}
	want := []string{
		`PATCH /repos/acme/claims/pulls/7 {"body":"Shows the payment date.","title":"Show the payment date"}`,
		`POST /repos/acme/claims/issues/7/comments {"body":"Checks pass."}`,
		`GET /repos/acme/claims/pulls/7 `,
	}
	if !reflect.DeepEqual(hub.calls[1:], want) {
		t.Fatalf("calls = %q", hub.calls[1:])
	}

	// GitHub's refusal reaches the agent with GitHub's words.
	taken := w.devpod(map[string]any{"repository": "claims", "work_branch": "agent/taken", "run": "run-2"})
	w.tool(taken, "run-2", builder, "push_branch", nil)
	if ok, _, msg = w.tool(taken, "run-2", builder, "create_pull_request", map[string]any{"title": "T", "body": "B"}); ok {
		t.Fatal("GitHub's refusal was reported as done")
	} else {
		mustContain(t, msg, "create_pull_request failed", "422", "A pull request already exists")
	}
}

func TestGitHubWithApprovalPushesAndOpensThePullRequest(t *testing.T) {
	w := newWorld(t)
	hub := newFakeGitHub(t)
	w.s.githubAPI = hub.srv.URL
	w.repository("claims", map[string]any{"kind": "github", "url": "https://github.com/acme/claims", "credential": "read-write", "token": secret})
	id := w.devpod(map[string]any{"repository": "claims", "work_branch": "agent/payment-date", "run": "run-1"})
	if ok, result, msg := w.tool(id, "run-1", builder, "create_pull_request", map[string]any{"title": "Payment date", "body": "B"}); !ok || result != awaitingApproval {
		t.Fatalf("ok %v: %v %s", ok, result, msg)
	}
	if len(hub.calls) != 0 || w.pod.count("push") != 0 {
		t.Fatal("GitHub was called before the approval")
	}
	status, out := w.call("POST", "/api/devpods/"+id+"/publish-requests/1/decision", map[string]any{"decision": "approved", "decided_by": "flo"})
	if status != 200 || out["state"] != requestDone || out["result"] != "Pull request created: https://github.com/acme/claims/pull/7" ||
		out["number"] != 7.0 || out["url"] != "https://github.com/acme/claims/pull/7" || w.pod.count("push:agent/payment-date") != 1 {
		t.Fatalf("status %d: %v", status, out)
	}

	// Without a credential that may write, nothing can go to GitHub.
	w.repository("readonly", map[string]any{"kind": "github", "url": "https://github.com/acme/claims", "credential": "read", "token": secret})
	ro := w.devpod(map[string]any{"repository": "readonly", "work_branch": "agent/x", "run": "run-3"})
	for _, tool := range []string{"push_branch", "create_pull_request"} {
		if ok, _, msg := w.tool(ro, "run-3", builder, tool, map[string]any{"title": "T", "body": "B"}); ok || !strings.Contains(msg, "may only read") || !strings.Contains(msg, "report_blocked") {
			t.Fatalf("%s: ok %v: %s", tool, ok, msg)
		}
	}
}

func TestARestartLosesNothing(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"approve_publish": true})
	id := w.devpod(map[string]any{
		"repository": "claims-build", "work_branch": "agent/a", "run": "run-1", "name": "shared",
		"protected": []string{"verify.sh"}, "rules": []map[string]any{{"tool": "run_command", "matches": "push", "message": "No pushing."}},
	})
	w.tool(id, "run-1", builder, "push_branch", nil)
	w.tool(id, "run-1", builder, "report_blocked", map[string]any{"reason": "Waiting."})
	w.advance(7 * time.Minute)
	w.tool(id, "run-1", builder, "read_file", map[string]any{"path": "a.txt"})
	before, _ := w.s.pod(id)

	registry := w.s.registry
	w.s = w.start(registry)
	w.handler = w.s.routes()
	after, ok := w.s.pod(id)
	if !ok || !reflect.DeepEqual(before, after) {
		t.Fatalf("after the restart:\n%+v\nbefore:\n%+v", after, before)
	}
	if after.LastActivity.Sub(after.Created) != 7*time.Minute || len(after.PublishRequests) != 1 || len(after.Blocked) != 1 || len(after.Holds) != 1 {
		t.Fatalf("record = %+v", after)
	}
	// The pod still works, with its rules, and is still found by its name.
	if ok, _, msg := w.tool(id, "run-1", builder, "write_file", map[string]any{"path": "verify.sh", "content": "x"}); ok || !strings.Contains(msg, "protected") {
		t.Fatalf("ok %v: %s", ok, msg)
	}
	if ok, _, msg := w.tool(id, "run-1", builder, "run_command", map[string]any{"command": "git status"}); !ok {
		t.Fatal(msg)
	}
	if status, out := w.call("POST", "/api/devpods", map[string]any{"repository": "claims-build", "work_branch": "agent/b", "run": "run-2", "name": "shared"}); status != 200 || out["id"] != id || out["reused"] != true {
		t.Fatalf("status %d: %v", status, out)
	}
	if w.pod.count("denied") != 0 {
		t.Fatalf("a call used the wrong token: %v", w.pod.called())
	}
}

func TestTheAPIWaitsUntilThePodsAreRead(t *testing.T) {
	w := newWorld(t)
	w.s.mu.Lock()
	w.s.loaded = false
	w.s.mu.Unlock()
	if status, _ := w.call("GET", "/api/devpods", nil); status != 503 {
		t.Fatalf("status %d", status)
	}
	if status, _ := w.call("GET", "/healthz", nil); status != 200 {
		t.Fatalf("healthz: status %d", status)
	}
}

func TestGitHostPullRequestLifecycle(t *testing.T) {
	w := newWorld(t)
	var opened map[string]any
	var commented map[string]any
	gitHost := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/claims-build.git/pulls":
			opened = body
			_ = json.NewEncoder(rw).Encode(map[string]any{"number": 1, "title": body["title"], "body": body["body"], "state": "open"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/repos/claims-build.git/pulls/1":
			_ = json.NewEncoder(rw).Encode(map[string]any{"number": 1, "title": body["title"], "body": body["body"], "state": "open"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/claims-build.git/pulls/1/comments":
			commented = body
			_ = json.NewEncoder(rw).Encode(map[string]any{"number": 1, "state": "open"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/repos/claims-build.git/pulls/1":
			_ = json.NewEncoder(rw).Encode(map[string]any{"number": 1, "title": "Updated", "body": "B", "state": "merged"})
		default:
			t.Fatalf("unexpected git-host request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer gitHost.Close()

	w.s.gitHostURL = gitHost.URL
	w.repository("claims-build", map[string]any{"url": gitHost.URL + "/claims-build.git"})
	id := w.devpod(map[string]any{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/pay", "run": "run-1"})
	w.pod.commits = []commit{{Hash: "c0ffee1", Subject: "Add pay", Author: builder}}
	ok, result, msg := w.tool(id, "run-1", builder, "create_pull_request", map[string]any{"title": "Pay", "body": "B"})
	if !ok {
		t.Fatal(msg)
	}
	out := as[map[string]any](t, result)
	if out["number"] != 1.0 || out["url"] != "/git/browse/claims-build.git?view=pull&pr=1" {
		t.Fatalf("result = %v", out)
	}
	if opened["head"] != "agent/pay" || opened["base"] != "main" {
		t.Fatalf("opened = %v", opened)
	}
	if ok, _, msg = w.tool(id, "run-1", builder, "update_pull_request", map[string]any{"title": "Updated"}); !ok {
		t.Fatal(msg)
	}
	if ok, _, msg = w.tool(id, "run-1", builder, "comment_on_pull_request", map[string]any{"body": "LGTM"}); !ok {
		t.Fatal(msg)
	}
	if commented["body"] != "LGTM" {
		t.Fatalf("commented = %v", commented)
	}
	ok, result, msg = w.tool(id, "run-1", builder, "get_pull_request", nil)
	if !ok {
		t.Fatal(msg)
	}
	got := as[map[string]any](t, result)
	if got["state"] != "merged" || got["merged"] != true || got["url"] != "/git/browse/claims-build.git?view=pull&pr=1" {
		t.Fatalf("get_pull_request = %v", got)
	}
}

func TestDevPodWithoutRepository(t *testing.T) {
	w := newWorld(t)
	// Branches without a repository are refused.
	for _, body := range []map[string]any{
		{"source_branch": "main", "run": "r1"},
		{"work_branch": "agent/x", "run": "r1"},
	} {
		status, out := w.call("POST", "/api/devpods", body)
		if status != 400 || !strings.Contains(as[string](t, out["error"]), "require repository") {
			t.Fatalf("%v: status %d: %v", body, status, out)
		}
	}

	status, out := w.call("POST", "/api/devpods", map[string]any{
		"run": "run-1", "name": "scratch",
		"protected": []string{"locked/**"},
		"rules":     []map[string]any{{"tool": "write_file", "path": "src/**", "matches": "secret", "message": "Blocked by rule."}},
	})
	if status != 200 || out["reused"] != false || out["repository"] != "" || out["source_branch"] != "" || out["work_branch"] != "" || out["start_commit"] != "" {
		t.Fatalf("status %d: %v", status, out)
	}
	id := as[string](t, out["id"])
	if got, want := w.pod.called(), []string{"protect"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("calls into the pod = %v, want %v", got, want)
	}

	// Pod spec has fsGroup 1000 and no credential volume; NetworkPolicy has DNS-only egress.
	podJSON, _ := json.Marshal(w.kube.pods["devpod-"+id])
	mustContain(t, string(podJSON), `"fsGroup":1000`)
	if strings.Contains(string(podJSON), `"credential"`) {
		t.Fatalf("pod without repository mounted a credential: %s", podJSON)
	}
	policyJSON, _ := json.Marshal(w.kube.policies["devpod-"+id])
	mustContain(t, string(policyJSON), `{"port":53,"protocol":"UDP"}`)
	var pol struct {
		Spec struct{ Egress []any }
	}
	_ = json.Unmarshal(policyJSON, &pol)
	if len(pol.Spec.Egress) != 1 {
		t.Fatalf("expected DNS-only egress, got %s", policyJSON)
	}

	// Timeout expiration uses configured defaultTimeoutSeconds (1800s / 30 min) and mode.
	status, cfgOut := w.call("GET", "/api/devpods/config", nil)
	if status != 200 || cfgOut["default_timeout_seconds"] != 1800.0 || cfgOut["default_timeout_mode"] != "since_last_usage" {
		t.Fatalf("devpods config = %d %v", status, cfgOut)
	}
	pods := w.list("/api/devpods")
	if len(pods) != 1 || pods[0]["repository"] != "" || pods[0]["expires"] != "2026-11-17T09:30:00Z" ||
		pods[0]["timeout_seconds"] != 1800.0 || pods[0]["timeout_mode"] != "since_last_usage" {
		t.Fatalf("listed = %v", pods)
	}

	// File operations and commands work without a git clone or git author setup.
	if ok, _, msg := w.tool(id, "run-1", builder, "write_file", map[string]any{"path": "notes.txt", "content": "hello"}); !ok {
		t.Fatalf("write_file failed: %s", msg)
	}
	if ok, _, msg := w.tool(id, "run-1", builder, "run_command", map[string]any{"command": "./verify.sh"}); !ok {
		t.Fatalf("run_command failed: %s", msg)
	}
	if w.pod.count("run:git config") != 0 {
		t.Fatalf("git config ran without repository: %v", w.pod.called())
	}

	// Git tools and git viewer endpoints are refused clearly.
	for _, tool := range []string{"push_branch", "create_pull_request", "update_pull_request", "get_pull_request", "comment_on_pull_request"} {
		if ok, _, msg := w.tool(id, "run-1", builder, tool, map[string]any{"title": "T", "body": "B"}); ok || !strings.Contains(msg, "requires a Git repository") {
			t.Fatalf("%s: ok %v: %s", tool, ok, msg)
		}
	}
	for _, endpoint := range []string{"/log", "/diff"} {
		if st, errBody := w.call("GET", "/api/devpods/"+id+endpoint, nil); st != 422 || !strings.Contains(as[string](t, errBody["error"]), "no repository") {
			t.Fatalf("%s: status %d: %v", endpoint, st, errBody)
		}
	}

	// Reuse by name with no repository, and no collision with a named pod that has a repository.
	status, reused := w.call("POST", "/api/devpods", map[string]any{"run": "run-2", "name": "scratch"})
	if status != 200 || reused["id"] != id || reused["reused"] != true {
		t.Fatalf("reuse: status %d: %v", status, reused)
	}
	w.repository("claims-build", nil)
	withRepo := w.devpod(map[string]any{"repository": "claims-build", "work_branch": "agent/a", "run": "run-3", "name": "scratch"})
	if withRepo == id {
		t.Fatal("named pod without repository collided with named pod with repository")
	}
}

func TestDevPodWithSourceCommit(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", nil)

	// Validation refusals: missing repo, missing source_branch, invalid commit format.
	for _, body := range []map[string]any{
		{"source_commit": "0123456", "run": "r1"},
		{"repository": "claims-build", "work_branch": "agent/a", "source_commit": "0123456", "run": "r1"},
		{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/a", "source_commit": "12345", "run": "r1"},
		{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/a", "source_commit": "HEAD~1", "run": "r1"},
		{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/a", "source_commit": strings.Repeat("a", 65), "run": "r1"},
	} {
		status, out := w.call("POST", "/api/devpods", body)
		if status != 400 {
			t.Fatalf("%v: status %d: %v", body, status, out)
		}
	}

	// Valid pinned commit creates the pod, forwards source_commit to /clone, and exposes it.
	const commit = "0123456789abcdef0123456789abcdef01234567"
	status, created := w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "source_branch": "main", "source_commit": "  0123456789ABCDEF0123456789abcdef01234567 ",
		"work_branch": "agent/pinned", "name": "pinned", "run": "run-1",
	})
	if status != 200 || created["source_commit"] != commit || created["start_commit"] != fakeStartCommit {
		t.Fatalf("create pinned: status %d: %v", status, created)
	}
	id := as[string](t, created["id"])
	if got := w.pod.bodies["/clone"]["source_commit"]; got != commit {
		t.Fatalf("/clone source_commit = %v, want %s", got, commit)
	}
	status, detail := w.call("GET", "/api/devpods/"+id, nil)
	if status != 200 || detail["source_commit"] != commit {
		t.Fatalf("detail: status %d: %v", status, detail)
	}
	if pods := w.list("/api/devpods"); len(pods) != 1 || pods[0]["source_commit"] != commit {
		t.Fatalf("list = %v", pods)
	}

	// Reuse succeeds when source_commit matches, and refuses with 409 when it differs or is omitted.
	status, reused := w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "source_branch": "main", "source_commit": strings.ToUpper(commit),
		"work_branch": "agent/pinned", "name": "pinned", "run": "run-2",
	})
	if status != 200 || reused["id"] != id || reused["reused"] != true {
		t.Fatalf("reuse matching source_commit: status %d: %v", status, reused)
	}
	for _, mismatch := range []map[string]any{
		{"repository": "claims-build", "source_branch": "main", "source_commit": "abcdef1", "work_branch": "agent/pinned", "name": "pinned", "run": "run-3"},
		{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/pinned", "name": "pinned", "run": "run-3"},
	} {
		st, errBody := w.call("POST", "/api/devpods", mismatch)
		if st != 409 || !strings.Contains(as[string](t, errBody["error"]), "source commit") {
			t.Fatalf("%v: status %d: %v", mismatch, st, errBody)
		}
	}

	// Unpinned named pod rejects reuse with a source_commit.
	_ = w.devpod(map[string]any{"repository": "claims-build", "source_branch": "main", "work_branch": "agent/tip", "name": "tip", "run": "run-4"})
	st, errBody := w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "source_branch": "main", "source_commit": "abcdef1",
		"work_branch": "agent/tip", "name": "tip", "run": "run-5",
	})
	if st != 409 || !strings.Contains(as[string](t, errBody["error"]), "source commit") {
		t.Fatalf("unpinned vs pinned reuse: status %d: %v", st, errBody)
	}

	// Clone rejection removes the failed pod cleanly.
	w.pod.failClone = true
	beforePods := len(w.kube.pods)
	st, _ = w.call("POST", "/api/devpods", map[string]any{
		"repository": "claims-build", "source_branch": "main", "source_commit": "abcdef1",
		"work_branch": "agent/fail", "run": "run-6",
	})
	if st != 502 || len(w.kube.pods) != beforePods {
		t.Fatalf("failed clone cleanup: status %d, pods %d != %d", st, len(w.kube.pods), beforePods)
	}
}

func TestDevPodTimeoutModesAndStepOverrides(t *testing.T) {
	w := newWorld(t)
	w.repository("claims-build", map[string]any{"timeout_seconds": 1800, "timeout_mode": "since_last_usage"})

	// Invalid step timeout parameters fail fast with 400.
	for _, bad := range []map[string]any{
		{"run": "r-bad-1", "timeout_seconds": 0},
		{"run": "r-bad-2", "timeout_mode": "never"},
	} {
		if st, _ := w.call("POST", "/api/devpods", bad); st != 400 {
			t.Fatalf("%v: status = %d, want 400", bad, st)
		}
	}

	// Step override with after_start: expires from creation even when an agent uses it and a run holds it.
	id := w.devpod(map[string]any{
		"repository": "claims-build", "work_branch": "agent/ttl", "run": "run-1",
		"timeout_seconds": 600, "timeout_mode": "after_start",
	})
	status, detail := w.call("GET", "/api/devpods/"+id, nil)
	if status != 200 || detail["timeout_seconds"] != 600.0 || detail["timeout_mode"] != "after_start" || detail["expires"] != "2026-11-17T09:10:00Z" {
		t.Fatalf("detail = %d %v", status, detail)
	}
	w.advance(9 * time.Minute)
	if ok, _, msg := w.tool(id, "run-1", builder, "read_file", map[string]any{"path": "a.txt"}); !ok {
		t.Fatal(msg)
	}
	// Tool usage does not push back an after_start expiration.
	_, detail = w.call("GET", "/api/devpods/"+id, nil)
	if detail["expires"] != "2026-11-17T09:10:00Z" {
		t.Fatalf("after_start expires shifted after tool use: %v", detail["expires"])
	}
	w.s.sweep(context.Background())
	if len(w.kube.names(w.kube.pods)) != 1 {
		t.Fatal("pod deleted before after_start timeout")
	}
	w.advance(2 * time.Minute)
	w.s.sweep(context.Background())
	if len(w.kube.names(w.kube.pods)) != 0 {
		t.Fatalf("after_start pod survived past expiration: %v", w.kube.names(w.kube.pods))
	}
}

func TestProviderCannotRebindCredentialOrSelectAnotherHost(t *testing.T) {
	w := newWorld(t)
	const path = "/api/git/repositories/test-identity"
	first := map[string]any{"kind": "gitlab", "url": "https://git.example/group/app.git", "credential": "read", "token": secret}
	if code, out := w.call(http.MethodPut, path, first); code != http.StatusOK {
		t.Fatalf("register: %d %v", code, out)
	}
	for _, bad := range []map[string]any{
		{"kind": "gitlab", "url": "https://elsewhere.example/group/app.git", "credential": "read"},
		{"kind": "gitlab", "url": "https://git.example/group/other.git", "credential": "read", "token": "replacement"},
		{"kind": "github", "url": "https://wrong.example/group/app.git"},
		{"kind": "gitlab", "url": "https://git.example/group%2Fother/app.git"},
		{"kind": "plain", "url": "https://token@git.example/app.git"},
	} {
		code, _ := w.call(http.MethodPut, path, bad)
		if code != http.StatusBadRequest && code != http.StatusConflict {
			t.Errorf("accepted changed identity: %d", code)
		}
		if w.kube.secret(credentialSecret("test-identity"), "token") != secret {
			t.Fatal("failed edit changed credential")
		}
	}
}

func TestReleasedHoldCannotUsePodOrReconciledReceipt(t *testing.T) {
	w := newWorld(t)
	const run = "test-lease"
	id := w.devpod(map[string]any{"run": run, "resource_key": "test-lease/root/web/1"})
	endpoint := "/api/devpods/" + id
	payload := map[string]any{"tool": "write_file", "args": map[string]any{"path": "receipt", "content": "one"}, "agent": builder, "run": run, "operation_id": "test-mutation"}
	if code, out := w.call(http.MethodPost, endpoint+"/tool", payload); code != 200 || out["ok"] != true {
		t.Fatalf("first operation %d %v", code, out)
	}
	for i := range 66 {
		if err := w.s.recordMutationReceipt(t.Context(), id, fmt.Sprintf("later-%d", i), i); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := w.call(http.MethodPost, endpoint+"/tool", payload); code != 200 || out["ok"] != true || w.pod.count("write_file:receipt") != 1 {
		t.Fatalf("old retry repeated: %d %v", code, out)
	}
	if code, _ := w.call(http.MethodPost, endpoint+"/release", map[string]string{"run": run}); code != 200 {
		t.Fatalf("release %d", code)
	}
	for _, op := range []string{"test-mutation", "new-mutation"} {
		payload["operation_id"] = op
		if _, out := w.call(http.MethodPost, endpoint+"/tool", payload); out["ok"] != false {
			t.Fatalf("released hold accepted: %v", out)
		}
	}
	if w.pod.count("write_file:receipt") != 1 {
		t.Fatalf("released call reached pod: %v", w.pod.called())
	}
}
