package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/sensitive"
)

// secretsStoreKind is the plan / resource-state kind for a Secrets Store.
const secretsStoreKind = "secrets_store"

var (
	// errSecretsStoreNameRequired is returned for a store declared without a name.
	errSecretsStoreNameRequired = errors.New("secrets_store: name is required")
	// errSecretsStoreSecretEmpty is returned when a declared secret's source
	// env var has no value in the environment or the local secret files.
	errSecretsStoreSecretEmpty = errors.New("is empty")
)

// secretsStoreListResponse is the body of GET .../secrets_store/stores.
type secretsStoreListResponse struct {
	Success bool                `json:"success"`
	Result  []secretsStoreEntry `json:"result"`
}

// secretsStoreEntry is one store in a list response.
type secretsStoreEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// secretsStoreCreateRequest is the body of POST .../secrets_store/stores.
type secretsStoreCreateRequest struct {
	Name string `json:"name"`
}

// secretsStoreCreateResponse is the response to a store create.
type secretsStoreCreateResponse struct {
	Result secretsStoreCreateResult `json:"result"`
}

// secretsStoreCreateResult carries the new store's ID.
type secretsStoreCreateResult struct {
	ID string `json:"id"`
}

// secretsStoreSecret is one entry of the bulk secret upsert body.
type secretsStoreSecret struct {
	Name   string   `json:"name"`
	Value  string   `json:"value"`
	Scopes []string `json:"scopes"`
}

// findSecretsStoreID returns the ID of the store named name, or "" if there
// is none (or the account has no Secrets Store access, which reports 404).
func (p *CloudflareProvider) findSecretsStoreID(ctx context.Context, name string) (string, error) {
	var resp secretsStoreListResponse

	path := fmt.Sprintf("/accounts/%s/secrets_store/stores", p.accountID)

	err := p.cf.Get(ctx, path, nil, &resp)
	if err != nil {
		if isCFNotFound(err) {
			return "", nil
		}

		return "", fmt.Errorf("GET %s: %w", path, err)
	}

	for _, store := range resp.Result {
		if store.Name == name {
			return store.ID, nil
		}
	}

	return "", nil
}

func (p *CloudflareProvider) planSecretsStore(
	ctx context.Context, decl config.CFSecretsStoreResource,
) (PlanItem, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return PlanItem{}, errSecretsStoreNameRequired
	}

	storeID, err := p.findSecretsStoreID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, fmt.Errorf("plan secrets_store %q: %w", decl.Name, err)
	}

	detail := ""
	if len(decl.Secrets) > 0 {
		detail = fmt.Sprintf("%d secret(s) synced", len(decl.Secrets))
	}

	if storeID == "" {
		return PlanItem{Kind: secretsStoreKind, Name: decl.Name, Action: PlanCreate, Detail: detail}, nil
	}

	if len(decl.Secrets) > 0 {
		return PlanItem{Kind: secretsStoreKind, Name: decl.Name, Action: PlanUpdate, Detail: detail}, nil
	}

	return PlanItem{Kind: secretsStoreKind, Name: decl.Name, Action: PlanNoOp, Detail: ""}, nil
}

// ensureSecretsStore creates the store if it is missing, then upserts every
// declared secret. Returns the store ID.
func (p *CloudflareProvider) ensureSecretsStore(
	ctx context.Context, cfg *config.NextDeployConfig, decl config.CFSecretsStoreResource,
) (string, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return "", errSecretsStoreNameRequired
	}

	storeID, err := p.findSecretsStoreID(ctx, decl.Name)
	if err != nil {
		return "", fmt.Errorf("list secrets_store stores: %w", err)
	}

	if storeID == "" {
		storeID, err = p.createSecretsStore(ctx, decl.Name)
		if err != nil {
			return "", err
		}
	} else {
		p.log.Info("Secrets Store already exists: %s (id=%s)", decl.Name, storeID)
	}

	if len(decl.Secrets) == 0 {
		return storeID, nil
	}

	batch, err := p.secretsStoreBatch(cfg, &decl)
	if err != nil {
		return "", err
	}

	secretsPath := fmt.Sprintf("/accounts/%s/secrets_store/stores/%s/secrets", p.accountID, storeID)

	err = p.cf.Post(ctx, secretsPath, batch, nil)
	if err != nil {
		return "", fmt.Errorf("sync secrets to store %q: %w", decl.Name, err)
	}

	p.log.Info("Secrets Store %s: synced %d secret(s)", decl.Name, len(batch))

	return storeID, nil
}

// createSecretsStore creates a store named name and records it as created
// this run.
func (p *CloudflareProvider) createSecretsStore(ctx context.Context, name string) (string, error) {
	var resp secretsStoreCreateResponse

	path := fmt.Sprintf("/accounts/%s/secrets_store/stores", p.accountID)

	err := p.cf.Post(ctx, path, secretsStoreCreateRequest{Name: name}, &resp)
	if err != nil {
		return "", fmt.Errorf("create secrets_store %q: %w", name, err)
	}

	p.markCreated(secretsStoreKind, name)
	p.log.Info("Secrets Store created: %s (id=%s)", name, resp.Result.ID)

	return resp.Result.ID, nil
}

// secretsStoreBatch resolves every declared secret (secret name → env var
// name) to its value: the process environment first, then the project's
// local secret sources. Every value is registered for log redaction.
//
//nolint:contextcheck // core.LoadLocalSecrets takes no ctx (core/secrets.go is outside this lint slice); follow-up: add a ctx variant.
func (p *CloudflareProvider) secretsStoreBatch(
	cfg *config.NextDeployConfig, decl *config.CFSecretsStoreResource,
) ([]secretsStoreSecret, error) {
	// Local sources are a fallback only: a value already in the environment
	// still syncs if they fail to load, so the failure is logged, not fatal.
	localSecrets, err := core.LoadLocalSecrets(cfg)
	if err != nil {
		p.log.Warn("Secrets Store %s: local secret sources unavailable, using the environment only: %v",
			decl.Name, err)
	}

	batch := make([]secretsStoreSecret, 0, len(decl.Secrets))

	for secretName, envVar := range decl.Secrets {
		val := strings.TrimSpace(os.Getenv(envVar))
		if val == "" && localSecrets != nil {
			val = strings.TrimSpace(localSecrets[envVar])
		}

		if val == "" {
			return nil, fmt.Errorf("secrets_store %q secret %q: env var %s %w",
				decl.Name, secretName, envVar, errSecretsStoreSecretEmpty)
		}

		sensitive.Register(val)

		batch = append(batch, secretsStoreSecret{Name: secretName, Value: val, Scopes: []string{"workers"}})
	}

	return batch, nil
}

func (p *CloudflareProvider) deleteSecretsStore(ctx context.Context, storeID string) error {
	path := fmt.Sprintf("/accounts/%s/secrets_store/stores/%s", p.accountID, storeID)

	err := p.cf.Delete(ctx, path, nil, nil)
	if err != nil {
		return fmt.Errorf("delete secrets store %s: %w", storeID, err)
	}

	return nil
}
