package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"gopkg.in/yaml.v3"

	"github.com/Wh-hub-n/k8s-admission-guard/internal/policy"
	"github.com/Wh-hub-n/k8s-admission-guard/internal/webhook"
)

type admissionReview struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Request    *admissionReq   `json:"request,omitempty"`
	Response   *admissionReply `json:"response,omitempty"`
}

type admissionReq struct {
	UID       string          `json:"uid"`
	Kind      struct{ Kind string } `json:"kind"`
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Operation string          `json:"operation"`
	Object    json.RawMessage `json:"object"`
}

type admissionReply struct {
	UID       string `json:"uid"`
	Allowed   bool   `json:"allowed"`
	Result    *struct {
		Message string `json:"message"`
	} `json:"status,omitempty"`
	PatchType string `json:"patchType,omitempty"`
	Patch     []byte `json:"patch,omitempty"`
}

func setupServer(t *testing.T) *httptest.Server {
	t.Helper()
	cfg := policy.DefaultConfig()
	metrics := webhook.NewMetrics()
	h := webhook.NewHandler(cfg, metrics, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mux.HandleFunc("/mutate", h.Mutate)
	mux.HandleFunc("/validate", h.Validate)
	mux.Handle("/metrics", metrics.Handler())
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// admit 模拟 kube-apiserver 的准入链：Mutating -> 应用 JSON Patch -> Validating。
// 断言与 deploy/kind/e2e.sh 保持一致，但不需要 Docker/kind。
func admit(t *testing.T, srv *httptest.Server, client *http.Client, caseName string) (json.RawMessage, admissionReply, admissionReply) {
	t.Helper()
	data, err := os.ReadFile(caseName + ".yaml")
	if err != nil {
		t.Fatalf("read %s.yaml: %v", caseName, err)
	}
	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode %s.yaml: %v", caseName, err)
	}
	obj, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("encode %s.yaml: %v", caseName, err)
	}
	kind := raw["kind"].(string)
	meta := raw["metadata"].(map[string]interface{})
	name := meta["name"].(string)

	send := func(path, uid string, payload json.RawMessage) admissionReply {
		body, err := json.Marshal(admissionReview{
			APIVersion: "admission.k8s.io/v1",
			Kind:       "AdmissionReview",
			Request: &admissionReq{
				UID:       uid,
				Namespace: "default",
				Name:      name,
				Operation: "CREATE",
				Object:    payload,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		bodyReq := admissionReview{}
		if err := json.Unmarshal(body, &bodyReq); err != nil {
			t.Fatal(err)
		}
		bodyReq.Request.Kind.Kind = kind
		body, _ = json.Marshal(bodyReq)

		httpResp, err := client.Post(srv.URL+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer httpResp.Body.Close()
		if httpResp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status = %d", path, httpResp.StatusCode)
		}
		var out admissionReview
		if err := json.NewDecoder(httpResp.Body).Decode(&out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if out.Response == nil {
			t.Fatal("nil admission response")
		}
		return *out.Response
	}

	mutateResp := send("/mutate", "uid-"+caseName+"-m", obj)
	patched := obj
	if mutateResp.PatchType == "JSONPatch" && len(mutateResp.Patch) > 0 {
		p, err := jsonpatch.DecodePatch(mutateResp.Patch)
		if err != nil {
			t.Fatalf("decode patch %s: %v", caseName, err)
		}
		patched, err = p.Apply(obj)
		if err != nil {
			t.Fatalf("apply patch %s: %v", caseName, err)
		}
	}
	validateResp := send("/validate", "uid-"+caseName+"-v", patched)
	return patched, mutateResp, validateResp
}

// TestE2EAdmissionFlow 完整复现 deploy/kind/e2e.sh 的四层断言。
func TestE2EAdmissionFlow(t *testing.T) {
	srv := setupServer(t)
	client := srv.Client()

	t.Run("deny cases match e2e.sh expectations", func(t *testing.T) {
		cases := []struct{ name, expect string }{
			{"deny-latest", "explicit non-latest tag"},
			{"deny-privileged", "privileged mode is forbidden"},
			{"deny-missing-labels", "missing required label"},
			{"deny-resource-limit", "exceeds max"},
		}
		for _, c := range cases {
			patched, _, vr := admit(t, srv, client, c.name)
			msg := ""
			if vr.Result != nil {
				msg = vr.Result.Message
			}
			if vr.Allowed || !strings.Contains(msg, c.expect) {
				t.Errorf("%s: expected denial containing %q, got allowed=%t msg=%q", c.name, c.expect, vr.Allowed, msg)
			}
			// 特权容器不能被注入与 privileged 冲突的 securityContext，
			// 否则 Kubernetes 内置校验会抢先报错，策略拒绝原因无法传回客户端。
			if c.name == "deny-privileged" {
				var obj struct {
					Spec struct {
						Template struct {
							Spec struct {
								Containers []struct {
									SecurityContext map[string]interface{} `json:"securityContext"`
								} `json:"containers"`
							} `json:"spec"`
						} `json:"template"`
					} `json:"spec"`
				}
				if err := json.Unmarshal(patched, &obj); err != nil {
					t.Fatal(err)
				}
				sc := obj.Spec.Template.Spec.Containers[0].SecurityContext
				for _, key := range []string{"allowPrivilegeEscalation", "runAsNonRoot"} {
					if _, ok := sc[key]; ok {
						t.Errorf("privileged container must not be injected with %q: %v", key, sc)
					}
				}
			}
		}
	})

	t.Run("compliant deployment is mutated", func(t *testing.T) {
		patched, mr, vr := admit(t, srv, client, "allow-compliant")
		if !vr.Allowed || mr.PatchType != "JSONPatch" {
			t.Fatalf("expected allowed with JSONPatch, got allowed=%t patchType=%q", vr.Allowed, mr.PatchType)
		}
		var obj struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							ImagePullPolicy string `json:"imagePullPolicy"`
							SecurityContext struct {
								RunAsNonRoot             bool `json:"runAsNonRoot"`
								ReadOnlyRootFilesystem   bool `json:"readOnlyRootFilesystem"`
								AllowPrivilegeEscalation bool `json:"allowPrivilegeEscalation"`
							} `json:"securityContext"`
							Resources struct {
								Requests map[string]string `json:"requests"`
								Limits   map[string]string `json:"limits"`
							} `json:"resources"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(patched, &obj); err != nil {
			t.Fatal(err)
		}
		c := obj.Spec.Template.Spec.Containers[0]
		if !c.SecurityContext.RunAsNonRoot || !c.SecurityContext.ReadOnlyRootFilesystem || c.SecurityContext.AllowPrivilegeEscalation {
			t.Errorf("unexpected securityContext: %+v", c.SecurityContext)
		}
		if c.Resources.Requests["cpu"] != "100m" || c.Resources.Limits["memory"] != "512Mi" {
			t.Errorf("unexpected resources: %+v", c.Resources)
		}
		if c.ImagePullPolicy != "IfNotPresent" {
			t.Errorf("unexpected imagePullPolicy: %q", c.ImagePullPolicy)
		}
	})

	t.Run("exempt annotation skips mutation", func(t *testing.T) {
		patched, mr, vr := admit(t, srv, client, "exempt-annotation")
		if !vr.Allowed || mr.PatchType != "" || len(mr.Patch) != 0 {
			t.Fatalf("expected allowed without patch, got allowed=%t patchType=%q", vr.Allowed, mr.PatchType)
		}
		var obj struct {
			Spec struct {
				Containers []map[string]interface{} `json:"containers"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(patched, &obj); err != nil {
			t.Fatal(err)
		}
		c := obj.Spec.Containers[0]
		// 与 deploy/kind/e2e.sh 口径一致：只断言没有 guard 注入的字段，
		// kube-apiserver 的 defaulting 可能补上 resources: {} 与 imagePullPolicy。
		if _, ok := c["securityContext"]; ok {
			t.Errorf("exempt pod should not have securityContext injected")
		}
		if res, ok := c["resources"].(map[string]interface{}); ok {
			if _, hasReq := res["requests"]; hasReq {
				t.Errorf("exempt pod should not have resources.requests injected")
			}
			if _, hasLim := res["limits"]; hasLim {
				t.Errorf("exempt pod should not have resources.limits injected")
			}
		}
		if c["imagePullPolicy"] == "IfNotPresent" {
			t.Errorf("exempt pod should not have guard default imagePullPolicy injected")
		}
	})

	t.Run("metrics expose denied and allowed counts", func(t *testing.T) {
		resp, err := client.Get(srv.URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		re := regexp.MustCompile(`(?m)^guard_admission_(denied|allowed)_total (\d+)$`)
		denied, allowed := 0, 0
		for _, m := range re.FindAllStringSubmatch(string(body), -1) {
			n, _ := strconv.Atoi(m[2])
			if m[1] == "denied" {
				denied = n
			} else {
				allowed = n
			}
		}
		if denied < 4 || allowed < 2 {
			t.Errorf("metrics denied=%d allowed=%d, want denied>=4 allowed>=2", denied, allowed)
		}
	})
}
