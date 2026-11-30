// Package config loads the explicitly selected or platform configuration file.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
)

const (
	defaultReadConcurrency       = 4
	defaultMetadataTTLSeconds    = 900
	defaultArtifactRetentionDays = 7
	defaultArtifactQuotaBytes    = int64(1073741824)
)

var (
	environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	profileName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)

// Profile is the non-secret configuration needed by Jira adapters.
// PATEnv is only the name of an environment variable; Resolve never reads it.
type Profile struct {
	Name                  string
	BaseURL               string
	Deployment            string
	PATEnv                string
	CABundle              string
	ReadConcurrency       int
	MetadataTTLSeconds    int
	ArtifactRetentionDays int
	ArtifactQuotaBytes    int64
}

// New returns an isolated configuration registry. It never reads credentials.
func New() *viper.Viper {
	v := viper.New()
	v.SetDefault("profile", "default")
	v.SetEnvPrefix("JIRACTL")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	return v
}

// Resolve returns the selected profile after applying Viper precedence.
// Credentials remain unread until construction of the HTTP transport.
func Resolve(v *viper.Viper, requirePAT bool) (Profile, error) {
	if v == nil {
		return Profile{}, errors.New("configuration registry is required")
	}
	name := strings.TrimSpace(v.GetString("profile"))
	if name == "" {
		return Profile{}, errors.New("profile name is required")
	}
	if !profileName.MatchString(name) {
		return Profile{}, errors.New("profile name is invalid")
	}
	prefix := "profiles." + name + "."
	profile := Profile{
		Name:                  name,
		BaseURL:               CanonicalBaseURL(v.GetString(prefix + "base_url")),
		Deployment:            strings.TrimSpace(v.GetString(prefix + "deployment")),
		PATEnv:                strings.TrimSpace(v.GetString(prefix + "pat_env")),
		CABundle:              strings.TrimSpace(v.GetString(prefix + "ca_bundle")),
		ReadConcurrency:       integerDefault(v, prefix+"read_concurrency", defaultReadConcurrency),
		MetadataTTLSeconds:    integerDefault(v, prefix+"metadata_ttl_seconds", defaultMetadataTTLSeconds),
		ArtifactRetentionDays: integerDefault(v, prefix+"artifact_retention_days", defaultArtifactRetentionDays),
		ArtifactQuotaBytes:    int64Default(v, prefix+"artifact_quota_bytes", defaultArtifactQuotaBytes),
	}
	if profile.BaseURL == "" {
		return Profile{}, fmt.Errorf("profile %q requires base_url", name)
	}
	if profile.CABundle != "" && !filepath.IsAbs(profile.CABundle) {
		configFile := v.ConfigFileUsed()
		if !filepath.IsAbs(configFile) {
			return Profile{}, fmt.Errorf("profile %q requires an absolute ca_bundle without a configuration file", name)
		}
		profile.CABundle = filepath.Join(filepath.Dir(configFile), profile.CABundle)
	}
	if profile.Deployment == "" {
		return Profile{}, fmt.Errorf("profile %q requires deployment", name)
	}
	if requirePAT && profile.PATEnv == "" {
		return Profile{}, fmt.Errorf("profile %q requires pat_env", name)
	}
	if profile.PATEnv != "" && !environmentName.MatchString(profile.PATEnv) {
		return Profile{}, fmt.Errorf("profile %q has invalid pat_env", name)
	}
	if profile.ReadConcurrency < 1 || profile.ReadConcurrency > 8 || profile.MetadataTTLSeconds < 1 ||
		profile.ArtifactRetentionDays < 1 || profile.ArtifactQuotaBytes < 1 {
		return Profile{}, fmt.Errorf("profile %q has invalid positive limits", name)
	}
	return profile, nil
}

// CanonicalBaseURL preserves the Jira context path and ignores trailing slashes.
func CanonicalBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func integerDefault(v *viper.Viper, key string, fallback int) int {
	if !v.IsSet(key) {
		return fallback
	}
	return v.GetInt(key)
}

func int64Default(v *viper.Viper, key string, fallback int64) int64 {
	if !v.IsSet(key) {
		return fallback
	}
	return v.GetInt64(key)
}

// Load reads only TOML. A missing platform default is allowed; an explicitly
// selected file must exist. Neither environment nor cwd selects the path.
func Load(v *viper.Viper, path string) error {
	explicit := path != ""
	if !explicit {
		dir, err := os.UserConfigDir()
		if err != nil {
			return fmt.Errorf("locate config directory: %w", err)
		}
		path = filepath.Join(dir, "jiractl", "config.toml")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("locate config file: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		if !explicit && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open config: %w", err)
	}
	defer f.Close()
	var values map[string]any
	if err := toml.NewDecoder(f).Decode(&values); err != nil {
		// Parser diagnostics can include configuration values. Do not echo them.
		return errors.New("invalid TOML configuration")
	}
	if containsCredential(values) {
		return errors.New("inline credentials are not supported in configuration")
	}
	if err := v.MergeConfigMap(values); err != nil {
		return err
	}
	v.SetConfigFile(path)
	return nil
}

// Reject literal credential fields at any depth. A future pat_env field names
// an environment variable, not its value, and is deliberately allowed.
func containsCredential(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			key = strings.ToLower(strings.ReplaceAll(key, "-", "_"))
			if strings.HasSuffix(key, "_pat") || strings.HasSuffix(key, "_token") || strings.HasSuffix(key, "_secret") {
				return true
			}
			switch key {
			case "pat", "token", "secret", "api_key", "password", "authorization":
				return true
			}
			if containsCredential(item) {
				return true
			}
		}
	case []any:
		for _, item := range value {
			if containsCredential(item) {
				return true
			}
		}
	}
	return false
}
