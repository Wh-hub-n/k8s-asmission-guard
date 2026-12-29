package policy

import (
	"encoding/json"
	"strings"
	"testing"
)

const compliantDeployment = `{
  "apiVersion": "apps/v1",
  "kind": "Deployment",
  "metadata": {"name": "demo", "namespace": "default", "labels": {"app": "demo", "env": "prod"}},
  "spec": {
    "template": {
      "metadata": {"labels": {"app": "demo", "env": "prod"}},
      "spec": {
        "containers": [{
          "name": "web",
          "image": "nginx:1.25.3",
          "livenessProbe": {"httpGet": {"path": "/", "port": 80}},
          "readinessProbe": {"httpGet": {"path": "/", "port": 80}},
          "resources": {"requests": {"cpu": "100m", "memory": "128Mi"}, "limits": {"cpu": "500m", "memory": "512Mi"}}
        }]
      }
    }
  }
}`

func request(kind, object string) *AdmissionRequest {
	return &AdmissionRequest{
		UID:       "test-uid",
		Kind:      GroupVersionKind{Kind: kind},
		Namespace: "default",
		Name:      "demo",
		Operation: "CREATE",
		Object:    json.RawMessage(object),
	}
}

func TestMutateInjectsDefaults(t *testing.T) {
	req := request("Deployment", `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo"},"spec":{"template":{"spec":{"containers":[{"name":"web","image":"nginx:1.25.3"}]}}}}`)
	ops, err := Mutate(req, DefaultConfig())
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	paths := map[string]bool{}
	for _, op := range ops {
		paths[op.Path] = true
	}
	want := []string{
		"/spec/template/spec/containers/0/imagePullPolicy",
		"/spec/template/spec/containers/0/securityContext",
		"/spec/template/spec/containers/0/resources",
	}
	for _, p := range want {
		if !paths[p] {
			t.Errorf("missing patch path %s; got %v", p, paths)
		}
	}
}

// 特权容器若被注入 allowPrivilegeEscalation: false / runAsNonRoot: true，
// 会先触发 Kubernetes 内置校验报错，导致 Validating Webhook 无法返回策略拒绝原因。
func TestMutateSkipsSecurityContextForPrivilegedContainer(t *testing.T) {
	obj := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo"},"spec":{"template":{"spec":{"containers":[{
		"name":"web","image":"nginx:1.25.3","securityContext":{"privileged":true}
	}]}}}}`
	ops, err := Mutate(request("Deployment", obj), DefaultConfig())
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	for _, op := range ops {
		if strings.HasPrefix(op.Path, "/spec/template/spec/containers/0/securityContext") {
			t.Errorf("privileged container should not receive securityContext patch, got %s", op.Path)
		}
	}
	if err := Validate(request("Deployment", obj), DefaultConfig()); err == nil || !strings.Contains(err.Error(), "privileged mode is forbidden") {
		t.Fatalf("Validate should reject privileged container with explicit reason, got %v", err)
	}
}

func TestMutateRespectsExplicitValues(t *testing.T) {
	obj := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo"},"spec":{"template":{"spec":{"containers":[{
		"name":"web","image":"nginx:1.25.3","imagePullPolicy":"Always",
		"securityContext":{"runAsNonRoot":false},
		"resources":{"requests":{"cpu":"250m"},"limits":{"memory":"1Gi"}}
	}]}}}}`
	ops, err := Mutate(request("Deployment", obj), DefaultConfig())
	if err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	for _, op := range ops {
		if op.Path == "/spec/template/spec/containers/0/imagePullPolicy" {
			t.Errorf("should not override explicit imagePullPolicy")
		}
		if op.Path == "/spec/template/spec/containers/0/securityContext/runAsNonRoot" {
			t.Errorf("should not override explicit runAsNonRoot")
		}
		if op.Path == "/spec/template/spec/containers/0/resources/requests/cpu" {
			t.Errorf("should not override explicit cpu request")
		}
	}
	found := false
	for _, op := range ops {
		if op.Path == "/spec/template/spec/containers/0/resources/limits/cpu" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected default cpu limit patch")
	}
}

func TestValidateAcceptsCompliant(t *testing.T) {
	if err := Validate(request("Deployment", compliantDeployment), DefaultConfig()); err != nil {
		t.Fatalf("expected allowed, got %v", err)
	}
}

func TestValidateRejectsLatestAndPrivileged(t *testing.T) {
	obj := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo"},"spec":{"template":{
		"metadata":{"labels":{"app":"demo","env":"prod"}},
		"spec":{"containers":[{"name":"web","image":"nginx:latest","securityContext":{"privileged":true}}]}
	}}}`
	err := Validate(request("Deployment", obj), DefaultConfig())
	if err == nil {
		t.Fatal("expected violations")
	}
	for _, want := range []string{"non-latest tag", "privileged mode", "readinessProbe"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error containing %q, got %q", want, err.Error())
		}
	}
}

func TestValidateRejectsMissingLabelsAndOversizedLimits(t *testing.T) {
	obj := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo"},"spec":{"template":{
		"spec":{"containers":[{"name":"web","image":"nginx:1.25.3",
			"livenessProbe":{"httpGet":{"path":"/","port":80}},
			"resources":{"limits":{"cpu":"16","memory":"32Gi"}}}]}
	}}}`
	err := Validate(request("Deployment", obj), DefaultConfig())
	if err == nil {
		t.Fatal("expected violations")
	}
	for _, want := range []string{"required label", "cpu limit", "memory limit"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected error containing %q, got %q", want, err.Error())
		}
	}
}

func TestValidateRejectsLatestPod(t *testing.T) {
	pod := `{"apiVersion":"v1","kind":"Pod","metadata":{"labels":{"app":"a","env":"prod"}},"spec":{"containers":[{"name":"c","image":"nginx:latest","livenessProbe":{"exec":{"command":["true"]}}}]}}`
	if err := Validate(request("Pod", pod), DefaultConfig()); err == nil {
		t.Fatal("expected denial for latest image in Pod")
	}
}

func TestValidateCronJobAndPod(t *testing.T) {
	pod := `{"apiVersion":"v1","kind":"Pod","metadata":{"labels":{"app":"job","env":"prod"}},"spec":{"containers":[{"name":"c","image":"busybox:1.36","livenessProbe":{"exec":{"command":["true"]}}}]}}`
	if err := Validate(request("Pod", pod), DefaultConfig()); err != nil {
		t.Errorf("Pod should pass: %v", err)
	}
	cron := `{"apiVersion":"batch/v1","kind":"CronJob","metadata":{"labels":{"app":"job","env":"prod"}},"spec":{"jobTemplate":{"spec":{"template":{"spec":{"containers":[{"name":"c","image":"busybox:1.36","livenessProbe":{"exec":{"command":["true"]}}}]}}}}}}`
	if err := Validate(request("CronJob", cron), DefaultConfig()); err != nil {
		t.Errorf("CronJob should pass: %v", err)
	}
}

func TestExemptAnnotationAndNamespace(t *testing.T) {
	obj := `{"apiVersion":"v1","kind":"Pod","metadata":{"annotations":{"k8s-admission-guard.io/exempt":"true"}},"spec":{"containers":[{"name":"c","image":"nginx:latest"}]}}`
	cfg := DefaultConfig()
	if !IsExempt(request("Pod", obj), cfg) {
		t.Error("expected annotation exemption")
	}
	req := request("Pod", obj)
	req.Namespace = "kube-system"
	if !IsExempt(req, cfg) {
		t.Error("expected namespace exemption")
	}
	req2 := request("Pod", obj)
	req2.Name = "k8s-admission-guard-webhook-0"
	if !IsExempt(req2, cfg) {
		t.Error("expected self exemption")
	}
}

func TestValidImageTag(t *testing.T) {
	cases := map[string]bool{
		"nginx:1.25.3":                       true,
		"registry.example.com/app:v2":        true,
		"nginx:latest":                       false,
		"nginx":                              false,
		"nginx@sha256:abcdef":                true,
		"registry.example.com:5000/app:1.0":  true,
		"":                                   false,
	}
	for image, want := range cases {
		if got := validImageTag(image); got != want {
			t.Errorf("validImageTag(%q) = %v, want %v", image, got, want)
		}
	}
}

func TestParseQuantity(t *testing.T) {
	cases := map[string]float64{
		"100m":  0.1,
		"4":     4,
		"512Mi": 512 * 1024 * 1024,
		"4Gi":   4 * 1024 * 1024 * 1024,
	}
	for s, want := range cases {
		got, err := parseQuantity(s)
		if err != nil || got != want {
			t.Errorf("parseQuantity(%q) = %v, %v; want %v", s, got, err, want)
		}
	}
}
