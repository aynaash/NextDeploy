package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/aynaash/nextdeploy/v2/cli/internal/server"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// sshDeploySession is the part of *server.ServerStruct that the SSH-backed
// commands (status, destroy, rollback, security check, secrets, logs traffic)
// use. Keeping it this small lets tests hand those commands a fake server.
type sshDeploySession interface {
	GetDeploymentServer() (string, error)
	ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error)
	ExecuteCommandWithStdin(
		ctx context.Context, serverName, command string, stdin io.Reader, stream io.Writer,
	) (string, error)
	CloseSSHConnection() error
}

// cloudflareControlPlane is the part of *serverless.CloudflareProvider that
// `apply` and `promote` use.
type cloudflareControlPlane interface {
	Initialize(ctx context.Context, cfg *config.NextDeployConfig) error
	Plan(ctx context.Context, cfg *config.NextDeployConfig) (*serverless.PlanResult, error)
	Apply(ctx context.Context, cfg *config.NextDeployConfig) (*serverless.PlanResult, error)
	Promote(ctx context.Context, cfg *config.NextDeployConfig) (string, error)
}

// remoteCommandDeps are the outside systems the deploy-management commands
// talk to: the deployment server over SSH and the serverless providers.
// Production code uses defaultRemoteCommandDeps; tests pass fakes.
type remoteCommandDeps struct {
	// openSSH connects to the deployment server named in nextdeploy.yml.
	openSSH func() (sshDeploySession, error)
	// newProvider builds a serverless provider by name ("aws", "cloudflare").
	newProvider func(providerName string, verbose bool) (serverless.Provider, error)
	// newCloudflare builds the Cloudflare provider for apply/promote.
	newCloudflare func() cloudflareControlPlane
	// rollbackServerless re-activates an older serverless deployment.
	rollbackServerless func(ctx context.Context, cfg *config.NextDeployConfig, opts serverless.RollbackOptions) error
}

// defaultRemoteCommandDeps wires the commands to the real SSH client and
// providers. The constructors are closures so each one can hand back the
// small interface the commands consume.
func defaultRemoteCommandDeps() remoteCommandDeps {
	return remoteCommandDeps{
		openSSH: func() (sshDeploySession, error) {
			srv, err := server.New(server.WithConfig(), server.WithSSH())
			if err != nil {
				return nil, fmt.Errorf("open SSH session: %w", err)
			}

			return srv, nil
		},
		newProvider: serverless.New,
		newCloudflare: func() cloudflareControlPlane {
			return serverless.NewCloudflareProvider()
		},
		rollbackServerless: serverless.Rollback,
	}
}
