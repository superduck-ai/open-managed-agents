package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	configFileEnv         = "CONFIG_FILE"
	configDirectoryName   = "config"
	configFileName        = "config.yaml"
	defaultConfigFilePath = configDirectoryName + "/" + configFileName
)

func findConfigFile() (string, bool, error) {
	if configuredPath, ok := os.LookupEnv(configFileEnv); ok {
		path, err := absoluteConfigFilePath(configuredPath)
		if err != nil {
			return "", false, err
		}
		if err := validateConfigFile(path); err != nil {
			return "", false, err
		}
		return path, true, nil
	}

	dir, err := os.Getwd()
	if err != nil {
		return "", false, fmt.Errorf("get working directory: %w", err)
	}
	for {
		path := filepath.Join(dir, configDirectoryName, configFileName)
		if info, statErr := os.Stat(path); statErr == nil {
			if !info.Mode().IsRegular() {
				return "", false, fmt.Errorf("config file %q must be a regular file", path)
			}
			return path, true, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", false, fmt.Errorf("stat config file %q: %w", path, statErr)
		}

		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return "", false, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", false, fmt.Errorf("stat go.mod in %q: %w", dir, statErr)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, nil
		}
		dir = parent
	}
}

func absoluteConfigFilePath(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New("CONFIG_FILE must not be empty")
	}
	expanded, err := expandConfiguredPath(trimmed, "CONFIG_FILE")
	if err != nil {
		return "", err
	}
	absolute, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("resolve CONFIG_FILE %q: %w", value, err)
	}
	return absolute, nil
}

func validateConfigFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat config file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("config file %q must be a regular file", path)
	}
	return nil
}

func loadYAMLConfig(path string) (Config, error) {
	input := newYAMLConfig()
	if err := readYAMLConfig(path, &input); err != nil {
		return Config{}, err
	}
	cfg := input.resolve()
	cfg.defaultOptionalConfigFile = filepath.Join(configFileDirectory(path), "optional", "optional.yaml")
	return cfg, nil
}

func readYAMLConfig[T any](path string, input *T) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file %q: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("decode config file %q: %w", path, err)
	}
	var extraDocument yaml.Node
	if err := decoder.Decode(&extraDocument); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("decode config file %q: %w", path, err)
		}
		return fmt.Errorf("decode config file %q: multiple YAML documents are not supported", path)
	}

	if err := validateYAMLNode(&document, reflect.TypeFor[T](), nil); err != nil {
		return fmt.Errorf("inspect config file %q: %w", path, err)
	}
	if err := document.Decode(input); err != nil {
		return fmt.Errorf("decode config file %q: %w", path, err)
	}
	return nil
}

// validateYAMLNode preserves strict unknown-field and null rejection before
// yaml.Node.Decode, which does not expose Decoder.KnownFields.
func validateYAMLNode(node *yaml.Node, target reflect.Type, prefix []string) error {
	return validateYAMLNodeWithAliases(node, target, prefix, make(map[*yaml.Node]struct{}))
}

func validateYAMLNodeWithAliases(node *yaml.Node, target reflect.Type, prefix []string, aliases map[*yaml.Node]struct{}) error {
	if node == nil || target == reflect.TypeFor[yaml.Node]() {
		return nil
	}
	if node.Tag == "!!null" {
		path := strings.Join(prefix, ".")
		if path == "" {
			path = "config"
		}
		return fmt.Errorf("%s must not be null", path)
	}
	target = yamlValueType(target)
	if target == reflect.TypeFor[MasterKeyConfig]() {
		target = reflect.TypeFor[yamlMasterKeyConfig]()
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			if err := validateYAMLNodeWithAliases(child, target, prefix, aliases); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		var fields map[string]reflect.Type
		if target.Kind() == reflect.Struct {
			fields = yamlFieldTypes(target)
		} else if target.Kind() != reflect.Map {
			return nil
		}
		for index := 0; index+1 < len(node.Content); index += 2 {
			name := node.Content[index].Value
			fieldType, ok := fields[name]
			if target.Kind() == reflect.Map {
				fieldType, ok = target.Elem(), true
			}
			if !ok {
				return fmt.Errorf("field %s not found in type %s", name, target)
			}
			if err := validateYAMLNodeWithAliases(node.Content[index+1], fieldType, appendYAMLPath(prefix, name), aliases); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		if target.Kind() != reflect.Slice && target.Kind() != reflect.Array {
			return nil
		}
		for index, child := range node.Content {
			path := appendYAMLPath(prefix, fmt.Sprintf("[%d]", index))
			if err := validateYAMLNodeWithAliases(child, target.Elem(), path, aliases); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		if _, seen := aliases[node.Alias]; seen {
			return fmt.Errorf("%s contains a recursive YAML alias", strings.Join(prefix, "."))
		}
		aliases[node.Alias] = struct{}{}
		defer delete(aliases, node.Alias)
		return validateYAMLNodeWithAliases(node.Alias, target, prefix, aliases)
	}
	return nil
}

type yamlOptional interface {
	yamlOptional()
}

var yamlOptionalType = reflect.TypeFor[yamlOptional]()

func yamlValueType(target reflect.Type) reflect.Type {
	for {
		if target.Kind() == reflect.Pointer {
			target = target.Elem()
			continue
		}
		if target.Implements(yamlOptionalType) {
			field, ok := target.FieldByName("value")
			if ok {
				target = field.Type
				continue
			}
		}
		return target
	}
}

func yamlFieldTypes(target reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, target.NumField())
	for index := range target.NumField() {
		field := target.Field(index)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		fields[name] = field.Type
	}
	return fields
}

func appendYAMLPath(prefix []string, value string) []string {
	path := make([]string, len(prefix), len(prefix)+1)
	copy(path, prefix)
	return append(path, value)
}

func configFileDirectory(path string) string {
	return filepath.Dir(path)
}

func resolveConfigPaths(cfg *Config, configDir string) error {
	paths := []struct {
		name  string
		value *string
	}{
		{name: "llm_provider_presets_file", value: &cfg.LLMProviderPresetsFile},
		{name: "llm_model_capabilities_file", value: &cfg.LLMModelCapabilitiesFile},
		{name: "optional_config_file", value: &cfg.OptionalConfigFile},
		{name: "pricing.snapshot_file", value: &cfg.Pricing.SnapshotFile},
		{name: "environment_runner.claude_path", value: &cfg.EnvironmentRunner.ClaudePath},
		{name: "environment_runner.manager_artifact.path", value: &cfg.EnvironmentRunner.ManagerArtifact.Path},
		{name: "code_session.jwt_signing_private_key_file", value: &cfg.CodeSession.JWTSigningPrivateKeyFile},
		{name: "code_session.upstream_proxy_ca_key_file", value: &cfg.CodeSession.UpstreamProxyCAKeyFile},
		{name: "code_session.brain_claim_token_file", value: &cfg.CodeSession.BrainClaimTokenFile},
		{name: "session_ports.label_key_file", value: &cfg.SessionPorts.LabelKeyFile},
	}
	if v := cfg.Vault.MasterKey.HashicorpVault; v != nil {
		paths = append(paths, struct {
			name  string
			value *string
		}{name: "vault.master_key.hashicorp_vault.token_file", value: &v.TokenFile}, struct {
			name  string
			value *string
		}{name: "vault.master_key.hashicorp_vault.ca_file", value: &v.CAFile})
	}
	if local := cfg.Vault.MasterKey.Local; local != nil {
		paths = append(paths, struct {
			name  string
			value *string
		}{name: "vault.master_key.local.kek_file", value: &local.KekFile})
		for i := range local.DecryptOnly {
			paths = append(paths, struct {
				name  string
				value *string
			}{
				name:  fmt.Sprintf("vault.master_key.local.decrypt_only[%d].kek_file", i),
				value: &local.DecryptOnly[i].KekFile,
			})
		}
	}
	for _, path := range paths {
		if strings.TrimSpace(*path.value) == "" {
			continue
		}
		resolved, err := expandConfiguredPath(*path.value, path.name)
		if err != nil {
			return err
		}
		if configDir != "" && !filepath.IsAbs(resolved) {
			resolved = filepath.Join(configDir, resolved)
		}
		*path.value = filepath.Clean(resolved)
	}
	return nil
}

func resolveSessionPortsAddresses(cfg *Config) error {
	if cfg.SessionPorts.InternalAdvertiseAddr == "" {
		return nil
	}
	expanded, err := expandEnvironment(strings.TrimSpace(cfg.SessionPorts.InternalAdvertiseAddr), "session_ports.internal_advertise_addr")
	if err != nil {
		return err
	}
	cfg.SessionPorts.InternalAdvertiseAddr = expanded
	return nil
}

func expandConfiguredPath(value, name string) (string, error) {
	expanded := strings.TrimSpace(value)
	if expanded == "~" || strings.HasPrefix(expanded, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %s: resolve home directory: %w", name, err)
		}
		if expanded == "~" {
			expanded = home
		} else {
			expanded = filepath.Join(home, strings.TrimPrefix(expanded, "~/"))
		}
	} else if strings.HasPrefix(expanded, "~") {
		return "", fmt.Errorf("expand %s: user-specific home paths are not supported: %q", name, value)
	}

	return expandEnvironment(expanded, name)
}

func expandEnvironment(value, name string) (string, error) {
	missing := ""
	expanded := os.Expand(value, func(key string) string {
		resolved, ok := os.LookupEnv(key)
		if !ok && missing == "" {
			missing = key
		}
		return resolved
	})
	if missing != "" {
		return "", fmt.Errorf("expand %s: environment variable %s is not set", name, missing)
	}
	return expanded, nil
}
