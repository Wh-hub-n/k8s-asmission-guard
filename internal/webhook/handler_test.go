package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wh-hub-n/k8s-admission-guard/internal/policy"
)

func postReview(t *testing.T, h *Handler, path, body string) policy.AdmissionReview {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	if path == "/mutate" {
		h.Mutate(rec, req)
	} else {
		h.Validate(rec, req)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out policy.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return out
}

func TestMutateEndpointReturnsJSONPatch(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(policy.DefaultConfig(), NewMetrics(), logger)
	body := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{
		"uid":"u-1","kind":{"kind":"Deployment"},"resource":{"resource":"deployments"},
		"operation":"CREATE","namespace":"default","name":"demo",
		"object":{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"demo"},
		"spec":{"template":{"spec":{"containers":[{"name":"web","image":"nginx:1.25.3"}]}}}}
	}}`
	out := postReview(t, h, "/mutate", body)
	if out.Kind != "AdmissionReview" || out.Response == nil {
		t.Fatalf("unexpected response: %+v", out)
	}
	if !out.Response.Allowed || out.Response.PatchType != "JSONPatch" || len(out.Response.Patch) == 0 {
		t.Fatalf("expected JSONPatch, got %+v", out.Response)
	}
	var ops []policy.PatchOp
	if err := json.Unmarshal(out.Response.Patch, &ops); err != nil {
		t.Fatalf("decode patch: %v", err)
	}
	if len(ops) < 3 {
		t.Errorf("expected at least 3 patch ops, got %d", len(ops))
	}
}

func TestValidateEndpointRejectsLatestImage(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(policy.DefaultConfig(), NewMetrics(), logger)
	body := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{
		"uid":"u-2","kind":{"kind":"Pod"},"resource":{"resource":"pods"},
		"operation":"CREATE","namespace":"default","name":"demo",
		"object":{"apiVersion":"v1","kind":"Pod","metadata":{"labels":{"app":"demo","env":"prod"}},
		"spec":{"containers":[{"name":"web","image":"nginx:latest","livenessProbe":{"exec":{"command":["true"]}}}]}}
	}}`
	out := postReview(t, h, "/validate", body)
	if out.Response.Allowed {
		t.Fatal("expected denial")
	}
	if out.Response.Result == nil || !strings.Contains(out.Response.Result.Message, "non-latest tag") {
		t.Fatalf("unexpected result: %+v", out.Response.Result)
	}
}

// TestDenialWireFormatMatchesKubernetes 校验拒绝详情使用 k8s.io/api/admission/v1
// 规定的 "status" JSON 字段（Go 字段名为 Result）。API Server 只识别 "status"，
// 若误写成 "result" 会导致 "denied the request without explanation"。
func TestDenialWireFormatMatchesKubernetes(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(policy.DefaultConfig(), NewMetrics(), logger)
	body := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{
		"uid":"u-wire","kind":{"kind":"Pod"},"operation":"CREATE","namespace":"default","name":"demo",
		"object":{"apiVersion":"v1","kind":"Pod","spec":{"containers":[{"name":"web","image":"nginx:latest"}]}}
	}}`
	rec := httptest.NewRecorder()
	h.Validate(rec, httptest.NewRequest(http.MethodPost, "/validate", strings.NewReader(body)))
	var wire struct {
		Response struct {
			Allowed bool `json:"allowed"`
			Status  *struct {
				Message string `json:"message"`
				Code    int32  `json:"code"`
			} `json:"status"`
		} `json:"response"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatalf("decode wire response: %v", err)
	}
	if wire.Response.Allowed {
		t.Fatal("expected denial")
	}
	if wire.Response.Status == nil || !strings.Contains(wire.Response.Status.Message, "non-latest tag") {
		t.Fatalf("k8s admission response missing status.message: %s", rec.Body.String())
	}
	if wire.Response.Status.Code != 403 {
		t.Fatalf("expected status.code=403, got %d", wire.Response.Status.Code)
	}
}

func TestMetricsExposeDeniedCount(t *testing.T) {
	m := NewMetrics()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(policy.DefaultConfig(), m, logger)
	body := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{
		"uid":"u-3","kind":{"kind":"Pod"},"operation":"CREATE","namespace":"default","name":"demo",
		"object":{"apiVersion":"v1","kind":"Pod","spec":{"containers":[{"name":"web","image":"nginx:latest"}]}}
	}}`
	postReview(t, h, "/validate", body)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !bytes.Contains(rec.Body.Bytes(), []byte("guard_admission_denied_total 1")) {
		t.Errorf("metrics missing denied count: %s", rec.Body.String())
	}
}

func TestRejectsWrongMethod(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(policy.DefaultConfig(), NewMetrics(), logger)
	rec := httptest.NewRecorder()
	h.Mutate(rec, httptest.NewRequest(http.MethodGet, "/mutate", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", rec.Code)
	}
}
