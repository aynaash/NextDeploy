package nextdeploy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/aynaash/nextdeploy/v2/shared"

	"gopkg.in/yaml.v3"
)

const (
	configFileName = "nextdeploy.yml"

	defaultPort               = 3000
	defaultHealthcheckRetries = 3
	defaultCPUThreshold       = 80
	defaultMemoryThreshold    = 75
	defaultDiskThreshold      = 90
	defaultRetentionDays      = 7

	configDirPerm  = 0o750
	configFilePerm = 0o600
)

var (
	errVolumeExists      = errors.New("volume already exists")
	errVolumeNotFound    = errors.New("volume not found")
	errPortExists        = errors.New("port already exists")
	errPortNotFound      = errors.New("port not found")
	errWebhookNotFound   = errors.New("webhook not found")
	errAppNameRequired   = errors.New("app name is required")
	errAppDomainRequired = errors.New("app domain is required")
	errRepoURLRequired   = errors.New("repository URL is required")
	errServerHostMissing = errors.New("deployment server host is required")
	errConfigMissing     = errors.New("nextdeploy.yml missing - run 'init' first")
)

// New creates a new Config with default values.
func New() *Config {
	return &Config{
		Version: "1.0",
		App: AppConfig{
			Name:        "",
			Environment: "production",
			Domain:      "",
			Port:        defaultPort,
		},
		Repository: Repository{
			URL:           "",
			Branch:        "main",
			AutoDeploy:    true,
			WebhookSecret: "",
		},
		Docker:     defaultDocker(),
		Deployment: defaultDeployment(),
		Database:   Database{Type: "", Host: "", Port: 0, Username: "", Password: "", Name: "", MigrateOnDeploy: false},
		Logging: Logging{
			Enabled:    true,
			Provider:   "nextdeploy",
			StreamLogs: true,
			LogPath:    "",
		},
		Monitoring: Monitoring{
			Enabled:         true,
			CPUThreshold:    defaultCPUThreshold,
			MemoryThreshold: defaultMemoryThreshold,
			DiskThreshold:   defaultDiskThreshold,
			Alert:           Alert{Email: "", SlackWebhook: "", NotifyOn: nil},
		},
		Backup: Backup{
			Enabled:       true,
			Frequency:     "daily",
			RetentionDays: defaultRetentionDays,
			Storage:       Storage{Provider: "", Bucket: "", Region: "", AccessKey: "", SecretKey: ""},
		},
		SSL: SSL{
			Enabled:   true,
			Provider:  "letsencrypt",
			Email:     "",
			AutoRenew: true,
		},
		Webhook: Webhook{OnSuccess: nil, OnFailure: nil},
	}
}

func defaultDocker() DockerConfig {
	return DockerConfig{
		Build: DockerBuild{
			Context:    ".",
			Dockerfile: "Dockerfile",
			NoCache:    false,
			Args:       make(map[string]string),
		},
		Image:    "",
		Registry: "",
		Push:     true,
	}
}

func defaultDeployment() Deployment {
	return Deployment{
		Server: Server{
			Host:    "",
			User:    "",
			SSHKey:  "",
			UseSudo: false,
		},
		Container: Container{
			Name:    "",
			Restart: "always",
			EnvFile: "",
			Volumes: nil,
			Ports:   nil,
			Healthcheck: ContainerHealthcheck{
				Path:     "",
				Interval: "30s",
				Timeout:  "5s",
				Retries:  defaultHealthcheckRetries,
			},
		},
	}
}

// Load reads a nextdeploy.yml file and returns a Config struct.
func Load(filename string) (*Config, error) {
	// #nosec G304
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	config := New()

	err = yaml.Unmarshal(data, config)
	if err != nil {
		shared.PackageLogger("YAML", "↪ YAML").Error("Failed to parse YAML")

		return nil, fmt.Errorf("failed to parse YAML: %w", err)
	}

	return config, nil
}

// Save writes the Config to a nextdeploy.yml file.
func (c *Config) Save(filename string) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("failed to marshal config to YAML: %w", err)
	}

	// Ensure the directory exists.
	dir := filepath.Dir(filename)
	if dir != "" {
		err = os.MkdirAll(dir, configDirPerm)
		if err != nil {
			return fmt.Errorf("failed to create directory: %w", err)
		}
	}

	err = os.WriteFile(filename, data, configFilePerm)
	if err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

// UpdateApp updates the app configuration.
func (c *Config) UpdateApp(name, environment, domain string, port int) {
	c.App.Name = name
	c.App.Environment = environment
	c.App.Domain = domain
	c.App.Port = port
}

// UpdateRepository updates the repository configuration.
func (c *Config) UpdateRepository(url, branch string, autoDeploy bool, webhookSecret string) {
	c.Repository.URL = url
	c.Repository.Branch = branch
	c.Repository.AutoDeploy = autoDeploy
	c.Repository.WebhookSecret = webhookSecret
}

// AddDockerBuildArg adds or updates a Docker build argument.
func (c *Config) AddDockerBuildArg(key, value string) {
	if c.Docker.Build.Args == nil {
		c.Docker.Build.Args = make(map[string]string)
	}

	c.Docker.Build.Args[key] = value
}

// RemoveDockerBuildArg removes a Docker build argument.
func (c *Config) RemoveDockerBuildArg(key string) {
	delete(c.Docker.Build.Args, key)
}

// AddContainerVolume adds a volume to the container configuration.
func (c *Config) AddContainerVolume(volume string) error {
	if slices.Contains(c.Deployment.Container.Volumes, volume) {
		return errVolumeExists
	}

	c.Deployment.Container.Volumes = append(c.Deployment.Container.Volumes, volume)

	return nil
}

// RemoveContainerVolume removes a volume from the container configuration.
func (c *Config) RemoveContainerVolume(volume string) error {
	return removeFirst(&c.Deployment.Container.Volumes, volume, errVolumeNotFound)
}

// AddContainerPort adds a port mapping to the container configuration.
func (c *Config) AddContainerPort(port string) error {
	if slices.Contains(c.Deployment.Container.Ports, port) {
		return errPortExists
	}

	c.Deployment.Container.Ports = append(c.Deployment.Container.Ports, port)

	return nil
}

// RemoveContainerPort removes a port mapping from the container configuration.
func (c *Config) RemoveContainerPort(port string) error {
	return removeFirst(&c.Deployment.Container.Ports, port, errPortNotFound)
}

// AddSuccessWebhook adds a webhook to be triggered on successful deployment.
func (c *Config) AddSuccessWebhook(url string) {
	c.Webhook.OnSuccess = append(c.Webhook.OnSuccess, url)
}

// RemoveSuccessWebhook removes a webhook from the success list.
func (c *Config) RemoveSuccessWebhook(url string) error {
	return removeFirst(&c.Webhook.OnSuccess, url, errWebhookNotFound)
}

// AddFailureWebhook adds a webhook to be triggered on failed deployment.
func (c *Config) AddFailureWebhook(url string) {
	c.Webhook.OnFailure = append(c.Webhook.OnFailure, url)
}

// RemoveFailureWebhook removes a webhook from the failure list.
func (c *Config) RemoveFailureWebhook(url string) error {
	return removeFirst(&c.Webhook.OnFailure, url, errWebhookNotFound)
}

// removeFirst deletes the first occurrence of value from *list, or returns
// notFound when it is absent.
func removeFirst(list *[]string, value string, notFound error) error {
	index := slices.Index(*list, value)
	if index < 0 {
		return notFound
	}

	*list = slices.Delete(*list, index, index+1)

	return nil
}

// Validate checks that cfg has the fields a deployment needs. The receiver is
// unused; the method is kept for API compatibility.
func (*Config) Validate(cfg *Config) error {
	switch {
	case cfg.App.Name == "":
		return errAppNameRequired
	case cfg.App.Domain == "":
		return errAppDomainRequired
	case cfg.Repository.URL == "":
		return errRepoURLRequired
	case cfg.Deployment.Server.Host == "":
		return errServerHostMissing
	default:
		return nil
	}
}

// ConfigOkay loads nextdeploy.yml from the current directory and validates it.
func (c *Config) ConfigOkay() (bool, error) {
	_, err := os.Stat(configFileName)
	if err != nil {
		if os.IsNotExist(err) {
			return false, errConfigMissing
		}

		return false, fmt.Errorf("config file error: %w", err)
	}

	loaded, err := Load(configFileName)
	if err != nil {
		return false, fmt.Errorf("failed to load nextdeploy.yml: %w", err)
	}

	err = c.Validate(loaded)
	if err != nil {
		return false, fmt.Errorf("invalid config: %w", err)
	}

	return true, nil
}
