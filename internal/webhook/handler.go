package webhook

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/Wh-hub-n/k8s-admission-guard/internal/policy"
)

const maxBodyBytes = 2 << 20

type Handler struct {
	cfg     policy.Config
	metrics *Metrics
	logger  *slog.Logger
}

func NewHandler(cfg policy.Config, m *Metrics, logger *slog.Logger) *Handler {
	return &Handler{cfg: cfg, metrics: m, logger: logger}
}

func (h *Handler) Mutate(w http.ResponseWriter, r *http.Request) {
	h.handle(w, r, true)
}

func (h *Handler) Validate(w http.ResponseWriter, r *http.Request) {
	h.handle(w, r, false)
}

func (h *Handler) handle(w http.ResponseWriter, r *http.Request, mutate bool) {
	start := time.Now()
	stage := "validate"
	if mutate {
		stage = "mutate"
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var review policy.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil {
		http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
		return
	}
	if review.APIVersion != "admission.k8s.io/v1" || review.Request == nil {
		http.Error(w, "unsupported AdmissionReview version or missing request", http.StatusBadRequest)
		return
	}

	req := review.Request
	resp := policy.AdmissionResponse{UID: req.UID, Allowed: true}
	reason := "ok"

	switch {
	case policy.IsExempt(req, h.cfg):
		reason = "exempt"
	case mutate:
		ops, err := policy.Mutate(req, h.cfg)
		if err != nil {
			deny(&resp, err.Error())
			reason = err.Error()
		} else if len(ops) > 0 {
			patch, err := json.Marshal(ops)
			if err != nil {
				deny(&resp, "marshal patch failed")
				reason = "marshal patch failed"
			} else {
				resp.PatchType = "JSONPatch"
				resp.Patch = patch
				reason = "injected defaults"
			}
		}
	default:
		if err := policy.Validate(req, h.cfg); err != nil {
			deny(&resp, err.Error())
			reason = err.Error()
		}
	}

	h.metrics.Record(req.Kind.Kind, resp.Allowed, time.Since(start))
	h.logger.Info("admission review",
		"stage", stage,
		"uid", req.UID,
		"operation", req.Operation,
		"kind", req.Kind.Kind,
		"namespace", req.Namespace,
		"name", req.Name,
		"allowed", resp.Allowed,
		"reason", reason,
		"duration_ms", time.Since(start).Milliseconds(),
	)

	out := policy.AdmissionReview{
		APIVersion: "admission.k8s.io/v1",
		Kind:       "AdmissionReview",
		Response:   &resp,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		h.logger.Error("encode response failed", "err", err)
	}
}

func deny(resp *policy.AdmissionResponse, message string) {
	resp.Allowed = false
	resp.Result = &policy.Status{
		Status:  "Failure",
		Message: message,
		Code:    403,
	}
}
