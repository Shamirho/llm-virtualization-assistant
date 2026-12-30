package config

import (
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Secret از نشت تصادفی رمزها و توکن‌ها در لاگ یا خروجی ترمینال جلوگیری می‌کند.
type Secret string

func (Secret) String() string          { return "[REDACTED]" }
func (Secret) GoString() string        { return "[REDACTED]" }
func (Secret) LogValue() slog.Value    { return slog.StringValue("[REDACTED]") }
func (s Secret) Value() string         { return string(s) }
func (s Secret) IsEmpty() bool         { return strings.TrimSpace(string(s)) == "" }

// Config تمام تنظیمات سرویس Gateway را یکجا نگه می‌دارد.
type Config struct {
	Server     ServerConfig
	Security   SecurityConfig
	Proxmox    ProxmoxConfig
	ESXi       ESXiConfig
	Operations OperationsSpec
	LabPolicy  LabPolicySpec
}

type ServerConfig struct {
	BindAddr       string
	LogLevel       string
	AuditLogPath   string
	DefaultTimeout time.Duration // ۱۲۰ ثانیه برای عملیات عادی
	CloneTimeout   time.Duration // ۳۰۰ ثانیه برای Clone
}

type SecurityConfig struct {
	ServiceToken       Secret // توکن Bearer بین Python و Gateway
	ApprovalHMACSecret Secret // کلید امضای توکن تأیید انسانی (HITL)
}

type ProxmoxConfig struct {
	URL         string
	TokenID     string
	TokenSecret Secret
	Node        string
	Pool        string
	Insecure    bool
}

type ESXiConfig struct {
	URL      string
	User     string
	Password Secret
	Insecure bool
}

// OperationsSpec ساختار فایل spec/operations.yaml
type OperationsSpec struct {
	Operations map[string]OperationRule `yaml:"operations"`
}

type OperationRule struct {
	RiskLevel        string `yaml:"risk_level"`        // L0, L1, L2, L3
	RequiresApproval bool   `yaml:"requires_approval"` // در Plan A برای L1..L3 برابر true
	Enabled          bool   `yaml:"enabled"`           // برای Allow-list
}

// LabPolicySpec ساختار فایل spec/lab_policy.yaml
type LabPolicySpec struct {
	MaxVCPU           int            `yaml:"max_vcpu"`
	MaxRAMMB          int            `yaml:"max_ram_mb"`
	MaxVMsPerProvider int            `yaml:"max_vms_per_provider"`
	NamePattern       string         `yaml:"name_pattern"`
	AllowedTemplates  []string       `yaml:"allowed_templates"`
	ProtectedVMs      []string       `yaml:"protected_vms"`
	NameRegex         *regexp.Regexp `yaml:"-"` // کامپایل‌شده در زمان بارگذاری
}

// Load تنظیمات را از متغیرهای محیطی و دو فایل YAML بارگذاری و اعتبارسنجی می‌کند.
func Load() (*Config, error) {
	cfg := &Config{
		Server: ServerConfig{
			BindAddr:       getEnv("GATEWAY_BIND", "127.0.0.1:8080"),
			LogLevel:       getEnv("GATEWAY_LOG_LEVEL", "info"),
			AuditLogPath:   getEnv("GATEWAY_AUDIT_LOG_PATH", "logs/gateway_audit.jsonl"),
			DefaultTimeout: 120 * time.Second,
			CloneTimeout:   300 * time.Second,
		},
		Security: SecurityConfig{
			ServiceToken:       Secret(os.Getenv("GATEWAY_SERVICE_TOKEN")),
			ApprovalHMACSecret: Secret(os.Getenv("APPROVAL_HMAC_SECRET")),
		},
		Proxmox: ProxmoxConfig{
			URL:         strings.TrimRight(getEnvAny("", "PVE_URL", "PVE_HOST"), "/"),
			TokenID:     os.Getenv("PVE_TOKEN_ID"),
			TokenSecret: Secret(os.Getenv("PVE_TOKEN_SECRET")),
			Node:        getEnv("PVE_NODE", "pve"),
			Pool:        os.Getenv("PVE_POOL"),
			Insecure:    resolvePVEInsecure(),
		},
		ESXi: ESXiConfig{
			URL:      getEnvAny("", "ESXI_URL", "GOVC_URL"),
			User:     getEnvAny("", "ESXI_USER", "GOVC_USERNAME"),
			Password: Secret(getEnvAny("", "ESXI_PASSWORD", "GOVC_PASSWORD")),
			Insecure: getEnvBool(getEnvAny("true", "ESXI_INSECURE", "GOVC_INSECURE"), true),
		},
	}

	opsPath := getEnv("SPEC_OPERATIONS_PATH", "../spec/operations.yaml")
	policyPath := getEnv("SPEC_LAB_POLICY_PATH", "../spec/lab_policy.yaml")

	if err := loadYAML(opsPath, &cfg.Operations); err != nil {
		return nil, fmt.Errorf("load operations spec (%s): %w", opsPath, err)
	}
	if err := loadYAML(policyPath, &cfg.LabPolicy); err != nil {
		return nil, fmt.Errorf("load lab policy (%s): %w", policyPath, err)
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func (c *Config) validate() error {
	if c.Security.ServiceToken.IsEmpty() {
		return fmt.Errorf("GATEWAY_SERVICE_TOKEN is required")
	}
	if c.Security.ApprovalHMACSecret.IsEmpty() {
		return fmt.Errorf("APPROVAL_HMAC_SECRET is required")
	}
	if c.LabPolicy.NamePattern != "" {
		re, err := regexp.Compile(c.LabPolicy.NamePattern)
		if err != nil {
			return fmt.Errorf("invalid name_pattern in lab_policy.yaml: %w", err)
		}
		c.LabPolicy.NameRegex = re
	}
	return nil
}

func loadYAML(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(data, target)
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}


func getEnvAny(fallback string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return fallback
}

func resolvePVEInsecure() bool {
	if raw := strings.TrimSpace(os.Getenv("PVE_INSECURE")); raw != "" {
		return parseBool(raw, true)
	}
	if raw := strings.TrimSpace(os.Getenv("PVE_VERIFY_SSL")); raw != "" {
		return !parseBool(raw, false)
	}
	return true
}

func parseBool(raw string, fallback bool) bool {
	parsed, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return parsed
}