package config

// LoadConfig delegates to Load so both entry points enforce identical
// ${ENV_VAR} expansion, strict YAML schema decoding, and validation.
func LoadConfig() (*NextDeployConfig, error) {
	return Load()
}
