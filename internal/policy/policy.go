package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// IsExempt 判断是否跳过准入控制：命名空间豁免、注解豁免，或属于 guard 自身。
func IsExempt(req *AdmissionRequest, cfg Config) bool {
	if req == nil {
		return true
	}
	if strings.HasPrefix(req.Name, GuardNamePrefix) || strings.HasPrefix(req.Namespace, GuardNamePrefix) {
		return true
	}
	for _, ns := range cfg.IgnoredNamespaces {
		if ns == req.Namespace {
			return true
		}
	}
	var meta struct {
		Metadata ObjectMeta `json:"metadata"`
	}
	if json.Unmarshal(req.Object, &meta) == nil {
		if meta.Metadata.Annotations[cfg.ExemptAnnotation] == "true" {
			return true
		}
	}
	return false
}

// extractPodSpec 根据工作负载类型定位 PodSpec 及其在 JSON 中的路径前缀。
func extractPodSpec(raw json.RawMessage, kind string) (*PodSpec, string, ObjectMeta, error) {
	var wl Workload
	if err := json.Unmarshal(raw, &wl); err != nil {
		return nil, "", ObjectMeta{}, fmt.Errorf("decode workload: %w", err)
	}

	switch kind {
	case "Pod":
		var spec PodSpec
		if err := json.Unmarshal(wl.Spec, &spec); err != nil {
			return nil, "", wl.Metadata, fmt.Errorf("decode Pod spec: %w", err)
		}
		return &spec, "/spec", wl.Metadata, nil

	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job":
		var s struct {
			Template *PodTemplateSpec `json:"template"`
		}
		if err := json.Unmarshal(wl.Spec, &s); err != nil || s.Template == nil {
			return nil, "", wl.Metadata, errors.New("missing spec.template")
		}
		return &s.Template.Spec, "/spec/template/spec", wl.Metadata, nil

	case "CronJob":
		var s struct {
			JobTemplate struct {
				Spec struct {
					Template *PodTemplateSpec `json:"template"`
				} `json:"spec"`
			} `json:"jobTemplate"`
		}
		if err := json.Unmarshal(wl.Spec, &s); err != nil || s.JobTemplate.Spec.Template == nil {
			return nil, "", wl.Metadata, errors.New("missing spec.jobTemplate.spec.template")
		}
		return &s.JobTemplate.Spec.Template.Spec, "/spec/jobTemplate/spec/template/spec", wl.Metadata, nil

	default:
		return nil, "", wl.Metadata, fmt.Errorf("unsupported workload kind: %s", kind)
	}
}

// Mutate 生成 RFC 6902 JSON Patch，注入安全上下文与默认资源配额。
// 使用 Patch 而非回传整个对象，可避免覆盖 webhook 未感知的新字段。
func Mutate(req *AdmissionRequest, cfg Config) ([]PatchOp, error) {
	if req == nil || IsExempt(req, cfg) {
		return nil, nil
	}
	spec, basePath, _, err := extractPodSpec(req.Object, req.Kind.Kind)
	if err != nil {
		return nil, err
	}

	var ops []PatchOp
	containers := []struct {
		path string
		ptr  *Container
	}{}
	for i := range spec.Containers {
		containers = append(containers, struct {
			path string
			ptr  *Container
		}{basePath + "/containers/" + strconv.Itoa(i), &spec.Containers[i]})
	}
	for i := range spec.InitContainers {
		containers = append(containers, struct {
			path string
			ptr  *Container
		}{basePath + "/initContainers/" + strconv.Itoa(i), &spec.InitContainers[i]})
	}
	for i := range spec.EphemeralContainers {
		containers = append(containers, struct {
			path string
			ptr  *Container
		}{basePath + "/ephemeralContainers/" + strconv.Itoa(i), &spec.EphemeralContainers[i]})
	}

	trueVal := true
	falseVal := false

	for _, c := range containers {
		ctr := c.ptr
		if ctr.ImagePullPolicy == "" {
			ops = append(ops, PatchOp{Op: "add", Path: c.path + "/imagePullPolicy", Value: cfg.DefaultImagePullPolicy})
		}

		// 特权容器跳过安全上下文注入：注入 allowPrivilegeEscalation: false / runAsNonRoot: true
		// 会与 privileged: true 冲突，先被 Kubernetes 内置校验拒绝（cannot set ...），
		// 使 Validating Webhook 无法返回明确的策略拒绝原因。交由 Validate 明确拦截。
		privileged := ctr.SecurityContext != nil && ctr.SecurityContext.Privileged != nil && *ctr.SecurityContext.Privileged
		if cfg.InjectSecurityContext && !privileged {
			defaults := map[string]interface{}{
				"runAsNonRoot":             trueVal,
				"readOnlyRootFilesystem":   trueVal,
				"allowPrivilegeEscalation": falseVal,
			}
			if ctr.SecurityContext == nil {
				ops = append(ops, PatchOp{Op: "add", Path: c.path + "/securityContext", Value: defaults})
			} else {
				sc := ctr.SecurityContext
				if sc.RunAsNonRoot == nil {
					ops = append(ops, PatchOp{Op: "add", Path: c.path + "/securityContext/runAsNonRoot", Value: trueVal})
				}
				if sc.ReadOnlyRootFilesystem == nil {
					ops = append(ops, PatchOp{Op: "add", Path: c.path + "/securityContext/readOnlyRootFilesystem", Value: trueVal})
				}
				if sc.AllowPrivilegeEscalation == nil {
					ops = append(ops, PatchOp{Op: "add", Path: c.path + "/securityContext/allowPrivilegeEscalation", Value: falseVal})
				}
			}
		}

		requests := map[string]string{}
		limits := map[string]string{}
		if ctr.Resources != nil {
			for k, v := range ctr.Resources.Requests {
				requests[k] = v
			}
			for k, v := range ctr.Resources.Limits {
				limits[k] = v
			}
		}
		if _, ok := requests["cpu"]; !ok {
			requests["cpu"] = cfg.DefaultCPURequest
		}
		if _, ok := requests["memory"]; !ok {
			requests["memory"] = cfg.DefaultMemoryRequest
		}
		if _, ok := limits["cpu"]; !ok {
			limits["cpu"] = cfg.DefaultCPULimit
		}
		if _, ok := limits["memory"]; !ok {
			limits["memory"] = cfg.DefaultMemoryLimit
		}

		if ctr.Resources == nil {
			ops = append(ops, PatchOp{Op: "add", Path: c.path + "/resources", Value: map[string]interface{}{
				"requests": requests,
				"limits":   limits,
			}})
		} else {
			if ctr.Resources.Requests == nil {
				ops = append(ops, PatchOp{Op: "add", Path: c.path + "/resources/requests", Value: requests})
			} else {
				for k, v := range requests {
					if _, exists := ctr.Resources.Requests[k]; !exists {
						ops = append(ops, PatchOp{Op: "add", Path: c.path + "/resources/requests/" + k, Value: v})
					}
				}
			}
			if ctr.Resources.Limits == nil {
				ops = append(ops, PatchOp{Op: "add", Path: c.path + "/resources/limits", Value: limits})
			} else {
				for k, v := range limits {
					if _, exists := ctr.Resources.Limits[k]; !exists {
						ops = append(ops, PatchOp{Op: "add", Path: c.path + "/resources/limits/" + k, Value: v})
					}
				}
			}
		}
	}
	return ops, nil
}

// Validate 执行硬性生产规范校验，返回所有违规项的汇总错误；nil 表示放行。
func Validate(req *AdmissionRequest, cfg Config) error {
	if req == nil || IsExempt(req, cfg) {
		return nil
	}
	spec, _, meta, err := extractPodSpec(req.Object, req.Kind.Kind)
	if err != nil {
		return err
	}

	var violations []string

	podLabels := meta.Labels
	if base := req.Object; len(base) > 0 {
		var wl Workload
		if json.Unmarshal(base, &wl) == nil && len(wl.Spec) > 0 {
			var probe struct {
				Template *PodTemplateSpec `json:"template"`
				JobTemplate struct {
					Spec struct {
						Template *PodTemplateSpec `json:"template"`
					} `json:"spec"`
				} `json:"jobTemplate"`
			}
			if json.Unmarshal(wl.Spec, &probe) == nil {
				if probe.Template != nil {
					podLabels = mergeLabels(meta.Labels, probe.Template.Metadata.Labels)
				} else if probe.JobTemplate.Spec.Template != nil {
					podLabels = mergeLabels(meta.Labels, probe.JobTemplate.Spec.Template.Metadata.Labels)
				}
			}
		}
	}
	for _, key := range cfg.RequireLabels {
		if podLabels[key] == "" {
			violations = append(violations, fmt.Sprintf("missing required label %q", key))
		}
	}

	if spec.HostNetwork {
		violations = append(violations, "hostNetwork is forbidden")
	}
	if spec.HostPID {
		violations = append(violations, "hostPID is forbidden")
	}
	if spec.HostIPC {
		violations = append(violations, "hostIPC is forbidden")
	}

	maxCPU, err := parseQuantity(cfg.MaxCPULimit)
	if err != nil {
		return fmt.Errorf("invalid maxCPULimit %q: %w", cfg.MaxCPULimit, err)
	}
	maxMem, err := parseQuantity(cfg.MaxMemoryLimit)
	if err != nil {
		return fmt.Errorf("invalid maxMemoryLimit %q: %w", cfg.MaxMemoryLimit, err)
	}

	check := func(ctr Container) {
		if !validImageTag(ctr.Image) {
			violations = append(violations, fmt.Sprintf("container %q: image %q must use an explicit non-latest tag or digest", ctr.Name, ctr.Image))
		}
		if ctr.SecurityContext != nil && ctr.SecurityContext.Privileged != nil && *ctr.SecurityContext.Privileged {
			violations = append(violations, fmt.Sprintf("container %q: privileged mode is forbidden", ctr.Name))
		}
		if cfg.RequireProbes && len(ctr.LivenessProbe) == 0 && len(ctr.ReadinessProbe) == 0 {
			violations = append(violations, fmt.Sprintf("container %q: livenessProbe or readinessProbe is required", ctr.Name))
		}
		if ctr.Resources != nil {
			if v, ok := ctr.Resources.Limits["cpu"]; ok {
				if q, err := parseQuantity(v); err == nil && q > maxCPU {
					violations = append(violations, fmt.Sprintf("container %q: cpu limit %s exceeds max %s", ctr.Name, v, cfg.MaxCPULimit))
				}
			}
			if v, ok := ctr.Resources.Limits["memory"]; ok {
				if q, err := parseQuantity(v); err == nil && q > maxMem {
					violations = append(violations, fmt.Sprintf("container %q: memory limit %s exceeds max %s", ctr.Name, v, cfg.MaxMemoryLimit))
				}
			}
		}
	}

	for _, list := range [][]Container{spec.Containers, spec.InitContainers, spec.EphemeralContainers} {
		for _, ctr := range list {
			check(ctr)
		}
	}

	if len(violations) > 0 {
		return errors.New(strings.Join(violations, "; "))
	}
	return nil
}

func mergeLabels(base, override map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}

// validImageTag 要求镜像带明确的非 latest 标签或 @sha256 摘要。
func validImageTag(image string) bool {
	if image == "" {
		return false
	}
	if idx := strings.LastIndex(image, "@"); idx >= 0 {
		return strings.HasPrefix(image[idx+1:], "sha256:")
	}
	last := image
	if idx := strings.LastIndex(image, "/"); idx >= 0 {
		last = image[idx+1:]
	}
	colon := strings.LastIndex(last, ":")
	if colon < 0 {
		return false
	}
	tag := last[colon+1:]
	return tag != "" && tag != "latest"
}

// parseQuantity 支持运维常用的 cpu/memory 资源写法，返回核心数或字节数。
func parseQuantity(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty quantity")
	}
	multipliers := []struct {
		suffix string
		factor float64
	}{
		{"Ti", 1024 * 1024 * 1024 * 1024},
		{"Gi", 1024 * 1024 * 1024},
		{"Mi", 1024 * 1024},
		{"Ki", 1024},
		{"T", 1e12},
		{"G", 1e9},
		{"M", 1e6},
		{"K", 1e3},
		{"m", 0.001},
	}
	for _, m := range multipliers {
		if strings.HasSuffix(s, m.suffix) {
			n, err := strconv.ParseFloat(strings.TrimSuffix(s, m.suffix), 64)
			if err != nil {
				return 0, err
			}
			return n * m.factor, nil
		}
	}
	return strconv.ParseFloat(s, 64)
}
