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

func (p *CloudflareProvider) findSecretsStoreID(ctx context.Context, name string) (string, error) {
	var resp struct {
		Success bool `json:"success"`
		Result  []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"result"`
	}

	path := fmt.Sprintf("/accounts/%s/secrets_store/stores", p.accountID)
	err := p.cf.Get(ctx, path, nil, &resp)
	if err != nil {
		if isCFNotFound(err) {
			return "", nil
		}

		return "", err
	}

	for _, s := range resp.Result {
		if s.Name == name {
			return s.ID, nil
		}
	}

	return "", nil
}

func (p *CloudflareProvider) planSecretsStore(ctx context.Context, decl config.CFSecretsStoreResource) (PlanItem, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return PlanItem{}, errors.New("secrets_store: name is required")
	}

	id, err := p.findSecretsStoreID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, fmt.Errorf("plan secrets_store %q: %w", decl.Name, err)
	}

	detail := ""
	if len(decl.Secrets) > 0 {
		detail = fmt.Sprintf("%d secret(s) synced", len(decl.Secrets))
	}

	if id == "" {
		return PlanItem{Kind: "secrets_store", Name: decl.Name, Action: PlanCreate, Detail: detail}, nil
	}

	if len(decl.Secrets) > 0 {
		return PlanItem{Kind: "secrets_store", Name: decl.Name, Action: PlanUpdate, Detail: detail}, nil
	}

	return PlanItem{Kind: "secrets_store", Name: decl.Name, Action: PlanNoOp}, nil
}

func (p *CloudflareProvider) ensureSecretsStore(ctx context.Context, cfg *config.NextDeployConfig, decl config.CFSecretsStoreResource) (string, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return "", errors.New("secrets_store: name is required")
	}

	id, err := p.findSecretsStoreID(ctx, decl.Name)
	if err != nil {
		return "", fmt.Errorf("list secrets_store stores: %w", err)
	}

	if id == "" {
		var resp struct {
			Result struct {
				ID string `json:"id"`
			} `json:"result"`
		}

		path := fmt.Sprintf("/accounts/%s/secrets_store/stores", p.accountID)
		err := p.cf.Post(ctx, path, map[string]string{"name": decl.Name}, &resp)
		if err != nil {
			return "", fmt.Errorf("create secrets_store %q: %w", decl.Name, err)
		}

		id = resp.Result.ID

		p.markCreated("secrets_store", decl.Name)
		p.log.Info("Secrets Store created: %s (id=%s)", decl.Name, id)
	} else {
		p.log.Info("Secrets Store already exists: %s (id=%s)", decl.Name, id)
	}

	if len(decl.Secrets) > 0 {
		localSecrets, _ := core.LoadLocalSecrets(cfg)

		var batch []map[string]any

		for secretName, envVar := range decl.Secrets {
			val := strings.TrimSpace(os.Getenv(envVar))
			if val == "" && localSecrets != nil {
				val = strings.TrimSpace(localSecrets[envVar])
			}

			if val == "" {
				return "", fmt.Errorf("secrets_store %q secret %q: env var %s is empty", decl.Name, secretName, envVar)
			}

			sensitive.Register(val)
			batch = append(batch, map[string]any{
				"name":   secretName,
				"value":  val,
				"scopes": []string{"workers"},
			})
		}

		secretsPath := fmt.Sprintf("/accounts/%s/secrets_store/stores/%s/secrets", p.accountID, id)
		err := p.cf.Post(ctx, secretsPath, batch, nil)
		if err != nil {
			return "", fmt.Errorf("sync secrets to store %q: %w", decl.Name, err)
		}

		p.log.Info("Secrets Store %s: synced %d secret(s)", decl.Name, len(batch))
	}

	return id, nil
}

func (p *CloudflareProvider) deleteSecretsStore(ctx context.Context, id string) error {
	path := fmt.Sprintf("/accounts/%s/secrets_store/stores/%s", p.accountID, id)

	return p.cf.Delete(ctx, path, nil, nil)
}
