package policy

import (
	"encoding/json"
	"fmt"
	"os"
)

const (
	// ExemptAnnotation 用于跳过单个工作负载的准入检查。
	ExemptAnnotation = "k8s-admission-guard.io/exempt"
	GuardNamePrefix  = "k8s-admission-guard"
)

// Config 定义注入默认值与校验规则，可通过 ConfigMap 挂载的 JSON 文件覆盖。
type Config struct {
	DefaultCPURequest     string   `json:"defaultCPURequest"`
	DefaultCPULimit       string   `json:"defaultCPULimit"`
	DefaultMemoryRequest  string   `json:"defaultMemoryRequest"`
	DefaultMemoryLimit    string   `json:"defaultMemoryLimit"`
	MaxCPULimit           string   `json:"maxCPULimit"`
	MaxMemoryLimit        string   `json:"maxMemoryLimit"`
	DefaultImagePullPolicy string  `json:"defaultImagePullPolicy"`
	InjectSecurityContext bool     `json:"injectSecurityContext"`
	RequireProbes         bool     `json:"requireProbes"`
	RequireLabels         []string `json:"requireLabels"`
	IgnoredNamespaces     []string `json:"ignoredNamespaces"`
	ExemptAnnotation      string   `json:"exemptAnnotation"`
}

// DefaultConfig 返回生产可用的默认策略。
func DefaultConfig() Config {
	return Config{
		DefaultCPURequest:      "100m",
		DefaultCPULimit:        "500m",
		DefaultMemoryRequest:   "128Mi",
		DefaultMemoryLimit:     "512Mi",
		MaxCPULimit:            "4",
		MaxMemoryLimit:         "4Gi",
		DefaultImagePullPolicy: "IfNotPresent",
		InjectSecurityContext:  true,
		RequireProbes:          true,
		RequireLabels:          []string{"app", "env"},
		IgnoredNamespaces:      []string{"kube-system", "kube-public", "kube-node-lease"},
		ExemptAnnotation:       ExemptAnnotation,
	}
}

// LoadConfig 从 JSON 文件加载配置；path 为空时使用默认配置。
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read policy config: %w", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse policy config: %w", err)
	}
	if cfg.ExemptAnnotation == "" {
		cfg.ExemptAnnotation = ExemptAnnotation
	}
	return cfg, nil
}

// AdmissionReview 是 k8s.io/api/admission/v1 的最小兼容子集，避免引入庞大的 k8s 客户端依赖。
type AdmissionReview struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	Request    *AdmissionRequest  `json:"request,omitempty"`
	Response   *AdmissionResponse `json:"response,omitempty"`
}

type AdmissionRequest struct {
	UID       string          `json:"uid"`
	Kind      GroupVersionKind `json:"kind"`
	Resource  GroupVersionResource `json:"resource"`
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Operation string          `json:"operation"`
	Object    json.RawMessage `json:"object"`
	OldObject json.RawMessage `json:"oldObject"`
}

type GroupVersionKind struct {
	Group   string `json:"group"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
}

type GroupVersionResource struct {
	Group    string `json:"group"`
	Version  string `json:"version"`
	Resource string `json:"resource"`
}

type AdmissionResponse struct {
	UID       string  `json:"uid"`
	Allowed   bool    `json:"allowed"`
	Result    *Status `json:"result,omitempty"`
	PatchType string  `json:"patchType,omitempty"`
	Patch     []byte  `json:"patch,omitempty"`
}

type Status struct {
	Status  string `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
	Code    int32  `json:"code,omitempty"`
}

type ObjectMeta struct {
	Name        string            `json:"name,omitempty"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type Workload struct {
	APIVersion string          `json:"apiVersion,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	Metadata   ObjectMeta      `json:"metadata"`
	Spec       json.RawMessage `json:"spec,omitempty"`
}

type PodTemplateSpec struct {
	Metadata ObjectMeta `json:"metadata,omitempty"`
	Spec     PodSpec    `json:"spec"`
}

type PodSpec struct {
	Containers           []Container `json:"containers"`
	InitContainers       []Container `json:"initContainers,omitempty"`
	EphemeralContainers  []Container `json:"ephemeralContainers,omitempty"`
	SecurityContext      interface{} `json:"securityContext,omitempty"`
	HostNetwork          bool        `json:"hostNetwork,omitempty"`
	HostPID              bool        `json:"hostPID,omitempty"`
	HostIPC              bool        `json:"hostIPC,omitempty"`
}

type Container struct {
	Name                     string                `json:"name"`
	Image                    string                `json:"image"`
	ImagePullPolicy          string                `json:"imagePullPolicy,omitempty"`
	SecurityContext          *SecurityContext      `json:"securityContext,omitempty"`
	Resources                *ResourceRequirements `json:"resources,omitempty"`
	LivenessProbe            json.RawMessage       `json:"livenessProbe,omitempty"`
	ReadinessProbe           json.RawMessage       `json:"readinessProbe,omitempty"`
}

type SecurityContext struct {
	RunAsNonRoot             *bool `json:"runAsNonRoot,omitempty"`
	ReadOnlyRootFilesystem   *bool `json:"readOnlyRootFilesystem,omitempty"`
	AllowPrivilegeEscalation *bool `json:"allowPrivilegeEscalation,omitempty"`
	Privileged               *bool `json:"privileged,omitempty"`
}

type ResourceRequirements struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type PatchOp struct {
	Op    string      `json:"op"`
	Path  string      `json:"path"`
	Value interface{} `json:"value"`
}
