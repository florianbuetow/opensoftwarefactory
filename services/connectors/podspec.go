package main

import (
	"net"
	"strconv"
	"strings"
)

// podSpec is the dev pod: two containers that share /workspace. Only git-helper sees the
// repository's credential, and neither container gets a Kubernetes service account token.
// The two servers get different tokens, so that whatever runs in work cannot call git-helper.
func (s *service) podSpec(p *devPod, repo *repository) map[string]any {
	return s.podSpecMulti(p, repo, nil)
}

func (s *service) podSpecMulti(p *devPod, repo *repository, checkouts []resolvedCheckout) map[string]any {
	token := func(key string) []map[string]any {
		return []map[string]any{{"name": "POD_TOKEN", "valueFrom": map[string]any{
			"secretKeyRef": map[string]any{"name": podName(p.ID), "key": key},
		}}}
	}
	workspace := map[string]any{"name": "workspace", "mountPath": "/workspace"}
	work := map[string]any{
		"name":            "work",
		"image":           s.cfg.image,
		"imagePullPolicy": s.cfg.pullPolicy,
		"command":         []string{"python", "/opt/devpod/toolserver.py"},
		"workingDir":      "/workspace",
		// The image's user 1000 has its home at /home/dev; the root filesystem stays writable
		// so that commands can use it and /tmp.
		"env": append(token("work-token"),
			map[string]any{"name": "HOME", "value": "/home/dev"},
			map[string]any{"name": "DEVPOD_WORKSPACE", "value": "/workspace"},
			map[string]any{"name": "BIND_HOST", "value": s.cfg.devPodLimits.BindHost},
			map[string]any{"name": "DEVPOD_MAX_BODY_BYTES", "value": strconv.Itoa(s.cfg.devPodLimits.MaxBodyBytes)},
			map[string]any{"name": "DEVPOD_OUTPUT_LIMIT", "value": strconv.Itoa(s.cfg.devPodLimits.OutputLimit)},
			map[string]any{"name": "DEVPOD_DEFAULT_TIMEOUT_SECONDS", "value": strconv.Itoa(s.cfg.devPodLimits.CommandDefaultTimeoutSeconds)},
			map[string]any{"name": "DEVPOD_MAX_TIMEOUT_SECONDS", "value": strconv.Itoa(s.cfg.devPodLimits.CommandMaxTimeoutSeconds)},
			map[string]any{"name": "DEVPOD_MAX_MATCHES", "value": strconv.Itoa(s.cfg.devPodLimits.SearchMaxMatches)},
			map[string]any{"name": "DEVPOD_MAX_ENTRIES", "value": strconv.Itoa(s.cfg.devPodLimits.ListMaxEntries)},
			map[string]any{"name": "DEVPOD_READ_LIMIT", "value": strconv.Itoa(s.cfg.devPodLimits.ReadLimit)},
			map[string]any{"name": "DEVPOD_MATCH_TEXT_LIMIT", "value": strconv.Itoa(s.cfg.devPodLimits.MatchTextLimit)},
			map[string]any{"name": "DEVPOD_SEARCH_TIMEOUT_SECONDS", "value": strconv.Itoa(s.cfg.devPodLimits.SearchTimeoutSeconds)},
			map[string]any{"name": "PORT", "value": strconv.Itoa(s.cfg.workPort)}),
		"ports": []map[string]any{{"name": "tools", "containerPort": s.cfg.workPort}},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "100m", "memory": "128Mi"},
			"limits":   map[string]any{"cpu": "1", "memory": "1Gi"},
		},
		"securityContext": map[string]any{
			"runAsUser": 1000, "runAsGroup": 1000, "runAsNonRoot": true, "allowPrivilegeEscalation": false,
			"capabilities": map[string]any{"drop": []string{"ALL"}},
		},
		"volumeMounts": []map[string]any{workspace},
	}
	helperMounts := []map[string]any{workspace}
	volumes := []map[string]any{{"name": "workspace", "emptyDir": map[string]any{}}}
	if repo != nil && repo.Credential != credentialNone && repo.GitHubInstallationID == nil {
		helperMounts = append(helperMounts, map[string]any{"name": "credential", "mountPath": "/credential", "readOnly": true})
		volumes = append(volumes, map[string]any{"name": "credential", "secret": map[string]any{
			"secretName": credentialSecret(repo.Name), "defaultMode": 0o400,
			"items": []map[string]any{{"key": "token", "path": "token"}},
		}})
	}
	for i := range checkouts {
		checkout := &checkouts[i]
		if checkout.repo.Credential == credentialNone || checkout.repo.GitHubInstallationID != nil {
			continue
		}
		volume := "credential-" + checkout.input.Alias
		helperMounts = append(helperMounts, map[string]any{"name": volume, "mountPath": "/credentials/" + checkout.input.Alias, "readOnly": true})
		volumes = append(volumes, map[string]any{"name": volume, "secret": map[string]any{
			"secretName": credentialSecret(checkout.repo.Name), "defaultMode": 0o400,
			"items": []map[string]any{{"key": "token", "path": "token"}},
		}})
	}
	helper := map[string]any{
		"name":            "git-helper",
		"image":           s.cfg.image,
		"imagePullPolicy": s.cfg.pullPolicy,
		"command":         []string{"python", "/opt/devpod/githelper.py"},
		"workingDir":      "/workspace",
		"env": append(token("helper-token"),
			map[string]any{"name": "DEVPOD_WORKSPACE", "value": "/workspace"},
			map[string]any{"name": "DEVPOD_CREDENTIAL_FILE", "value": "/credential/token"},
			map[string]any{"name": "GITHELPER_STATE_DIR", "value": "/var/lib/githelper"},
			map[string]any{"name": "GITHELPER_HOME", "value": "/tmp/githelper-home"},
			map[string]any{"name": "BIND_HOST", "value": s.cfg.devPodLimits.BindHost},
			map[string]any{"name": "DEVPOD_MAX_BODY_BYTES", "value": strconv.Itoa(s.cfg.devPodLimits.MaxBodyBytes)},
			map[string]any{"name": "GITHELPER_WORK_UID", "value": strconv.Itoa(s.cfg.devPodLimits.WorkUID)},
			map[string]any{"name": "GITHELPER_GUARD_UID", "value": strconv.Itoa(s.cfg.devPodLimits.GuardUID)},
			map[string]any{"name": "GITHELPER_WORK_GID", "value": strconv.Itoa(s.cfg.devPodLimits.WorkGID)},
			map[string]any{"name": "GITHELPER_GIT_TIMEOUT_SECONDS", "value": strconv.Itoa(s.cfg.devPodLimits.GitTimeoutSeconds)},
			map[string]any{"name": "GITHELPER_VIEW_LIMIT", "value": strconv.Itoa(s.cfg.devPodLimits.GitViewLimit)},
			map[string]any{"name": "PORT", "value": strconv.Itoa(s.cfg.helperPort)}),
		"ports": []map[string]any{{"name": "git", "containerPort": s.cfg.helperPort}},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "25m", "memory": "64Mi"},
			"limits":   map[string]any{"cpu": "500m", "memory": "512Mi"},
		},
		// Root, but only with what it takes to change the owner and mode of files of user 1000
		// and to run git on the workspace as user 1000.
		"securityContext": map[string]any{
			"runAsUser": 0, "runAsGroup": 0, "runAsNonRoot": false, "allowPrivilegeEscalation": false,
			"capabilities": map[string]any{"drop": []string{"ALL"}, "add": []string{"CHOWN", "FOWNER", "DAC_OVERRIDE", "SETUID", "SETGID"}},
		},
		"volumeMounts": helperMounts,
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": podName(p.ID), "namespace": s.cfg.podNamespace,
			"labels":      map[string]string{"app": "devpod", "devpod-id": p.ID},
			"annotations": map[string]string{"opensoftwarefactory/repository": p.Repository, "opensoftwarefactory/work-branch": p.WorkBranch},
		},
		"spec": map[string]any{
			"automountServiceAccountToken":  false,
			"enableServiceLinks":            false,
			"restartPolicy":                 "Always",
			"terminationGracePeriodSeconds": 5,
			"securityContext":               map[string]any{"fsGroup": 1000, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			// Names of factory services, such as the demo Git host, resolve as they do in the
			// factory's own namespace.
			"dnsConfig":  map[string]any{"searches": []string{s.cfg.factoryNamespace + ".svc.cluster.local"}},
			"containers": []map[string]any{work, helper},
			"volumes":    volumes,
		},
	}
}

// networkPolicy lets the pod reach DNS and its repository's host only, and be reached by
// the connector service only. Both containers share the pod's network.
func (s *service) networkPolicy(id string, repo *repository) map[string]any {
	return s.networkPolicyMulti(id, repo, nil)
}

func (s *service) networkPolicyMulti(id string, repo *repository, checkouts []resolvedCheckout) map[string]any {
	tcp := func(port int) map[string]any { return map[string]any{"protocol": "TCP", "port": port} }
	egress := []map[string]any{{"ports": []map[string]any{{"protocol": "UDP", "port": 53}, tcp(53)}}}
	if rule := s.repositoryEgress(repo); rule != nil {
		egress = append(egress, rule)
	}
	for i := range checkouts {
		checkout := &checkouts[i]
		if rule := s.repositoryEgress(&checkout.repo); rule != nil {
			egress = append(egress, rule)
		}
	}
	return map[string]any{
		"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
		"metadata": map[string]any{
			"name": podName(id), "namespace": s.cfg.podNamespace,
			"labels": map[string]string{"app": "devpod", "devpod-id": id},
		},
		"spec": map[string]any{
			"podSelector": map[string]any{"matchLabels": map[string]string{"devpod-id": id}},
			"policyTypes": []string{"Ingress", "Egress"},
			"ingress": []map[string]any{{
				"from": []map[string]any{{
					"namespaceSelector": map[string]any{"matchLabels": map[string]string{"kubernetes.io/metadata.name": s.cfg.factoryNamespace}},
					"podSelector":       map[string]any{"matchLabels": map[string]string{"app.kubernetes.io/name": "connectors"}},
				}},
				"ports": []map[string]any{tcp(s.cfg.workPort), tcp(s.cfg.helperPort)},
			}},
			"egress": egress,
		},
	}
}

// repositoryEgress is the rule that opens the way to the repository's host. A service of the
// cluster (a name without a dot, or name.namespace[.svc...]) is matched by the pods that carry
// its name as app.kubernetes.io/name; any other host by the addresses it resolves to now.
func (s *service) repositoryEgress(repo *repository) map[string]any {
	if repo == nil {
		return nil
	}
	host, port, err := repositoryHost(repo.URL)
	if err != nil {
		return nil
	}
	labels := strings.Split(host, ".")
	inCluster := len(labels) == 1 || (len(labels) >= 3 && labels[2] == "svc") || (len(labels) == 2 && net.ParseIP(host) == nil && labels[1] == s.cfg.factoryNamespace)
	if inCluster && net.ParseIP(host) == nil {
		namespace := s.cfg.factoryNamespace
		if len(labels) > 1 {
			namespace = labels[1]
		}
		return map[string]any{"to": []map[string]any{{
			"namespaceSelector": map[string]any{"matchLabels": map[string]string{"kubernetes.io/metadata.name": namespace}},
			"podSelector":       map[string]any{"matchLabels": map[string]string{"app.kubernetes.io/name": labels[0]}},
		}}}
	}
	addresses := []string{host}
	if net.ParseIP(host) == nil {
		if addresses, err = s.resolve(host); err != nil || len(addresses) == 0 {
			s.log.Warn("the repository's host does not resolve; the dev pod gets no way out to it", "host", host, "error", err)
			return nil
		}
	}
	to := []map[string]any{}
	for _, address := range addresses {
		ip := net.ParseIP(address)
		if ip == nil {
			continue
		}
		bits := "/128"
		if ip.To4() != nil {
			bits = "/32"
		}
		to = append(to, map[string]any{"ipBlock": map[string]any{"cidr": ip.String() + bits}})
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		s.log.Warn("the repository's port is not a number; the dev pod gets no way out to it", "host", host, "port", port, "error", err)
		return nil
	}
	return map[string]any{"to": to, "ports": []map[string]any{{"protocol": "TCP", "port": number}}}
}
