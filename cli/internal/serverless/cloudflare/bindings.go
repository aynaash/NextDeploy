package cloudflare

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"
)

// Defaults applied when CloudflareConfig fields are unset.
const (
	defaultR2AssetsBindingName = "ASSETS"

	cfNodeCompatFlag   = "nodejs_compat"
	cfNodeCompatV2Flag = "nodejs_compat_v2"

	// Rate limiter periods (seconds) the Workers runtime accepts.
	cfRateLimitPeriodShort = 10
	cfRateLimitPeriodLong  = 60

	// Resolver kinds for `ref:` lookups, also used as error prefixes.
	bindingRefKindHyperdrive   = "hyperdrive"
	bindingRefKindSecretsStore = "secrets_store"
)

// Sentinel errors for Worker metadata validation. Their text is embedded in
// the wrapping message so the user-visible error strings stay unchanged.
var (
	errDuplicateWorkerBindingName = errors.New("duplicate Worker binding name")
	errInvalidWorkerCompatDate    = errors.New("invalid cloudflare compatibility_date")
	errWorkerMissingNodeCompat    = errors.New(`must include "nodejs_compat" or "nodejs_compat_v2"`)
	errCFBindingRefNotProvisioned = errors.New("not found in provisioned resources")
	errCFBindingFieldRequired     = errors.New("required")
)

// workerBindingUnion is the SDK's binding union, aliased for readability.
type workerBindingUnion = workers.ScriptUpdateParamsMetadataBindingUnion

// defaultCFCompatibilityFlags returns the compatibility flags used when the
// config sets none. From config.CFNodeCompatDefaultDate on, workerd enables
// Node.js compatibility by itself, so no flag is sent. A fresh slice each call
// keeps callers from sharing state.
func defaultCFCompatibilityFlags(compatDate string) []string {
	if config.CFNodeCompatIsDefault(compatDate) {
		return []string{}
	}

	return []string{cfNodeCompatFlag}
}

// refResolver returns a CF resource UUID for a (kind, name) pair previously
// stashed by ProvisionResources. Returns ("", false) if unknown.
type refResolver func(kind, name string) (string, bool)

// noResolver is used by callers that don't have a provisioned-ID map.
// Bindings with `ref:` will then fail with a clear error.
func noResolver(string, string) (string, bool) { return "", false }

// buildScriptMetadata translates the user's CloudflareConfig + auto-derived
// per-app R2 bucket into a workers.ScriptUpdateParamsMetadata ready to upload.
//
// `defaultBucket` is the auto-derived R2 asset bucket name. If the user did
// not declare an ASSETS R2 binding in YAML, we auto-inject an ASSETS binding
// pointing at defaultBucket so compiled Next.js assets and SSG/ISR pages can
// be served. If they declared an explicit ASSETS binding, we trust their custom bucket.
//
// `resolveRef` resolves `ref:` shortcuts on bindings (e.g. hyperdrive.ref) to
// the CF UUID stashed by ProvisionResources. Pass noResolver if no IaC layer
// has run yet — bindings using `ref:` will then error.
//
// `secrets` is the set of secret_text bindings to attach. Pass nil to leave
// secrets untouched — but note: CF's binding metadata is replace-not-merge
// at upload time, so omitting secrets on a re-deploy WILL strip every
// previously-attached secret from the script. Callers that don't want that
// must pass the full secret map (which is what the deploy orchestration
// does — secrets are loaded pre-compute and threaded through here).
func buildScriptMetadata(
	cfg *config.CloudflareConfig,
	defaultBucket string,
	resolveRef refResolver,
	secrets map[string]string,
) (workers.ScriptUpdateParamsMetadata, error) {
	compatDate, flags := workerCompatSettings(cfg)

	err := validateWorkerCompatibility(compatDate, flags)
	if err != nil {
		return workers.ScriptUpdateParamsMetadata{}, err
	}

	bindings, err := buildBindings(cfg, defaultBucket, resolveRef)
	if err != nil {
		return workers.ScriptUpdateParamsMetadata{}, err
	}

	bindings = appendSecretTextBindings(bindings, secrets)

	err = checkDuplicateWorkerBindingNames(bindings)
	if err != nil {
		return workers.ScriptUpdateParamsMetadata{}, err
	}

	meta := workers.ScriptUpdateParamsMetadata{
		MainModule:         cloudflare.F(workerBundleEntryName),
		CompatibilityDate:  cloudflare.F(compatDate),
		CompatibilityFlags: cloudflare.F(flags),
		Bindings:           cloudflare.F(bindings),
		Observability:      cloudflare.F(buildObservability(cfg)),
	}

	if cfg != nil {
		applyWorkerScriptControls(&meta, cfg)
	}

	return meta, nil
}

// workerCompatSettings returns the compatibility date and flags from cfg,
// falling back to the NextDeploy defaults for unset values.
func workerCompatSettings(cfg *config.CloudflareConfig) (compatDate string, flags []string) {
	compatDate = config.LatestCFCompatDate
	if cfg != nil && cfg.CompatibilityDate != "" {
		compatDate = cfg.CompatibilityDate
	}

	if cfg != nil && len(cfg.CompatibilityFlags) > 0 {
		return compatDate, cfg.CompatibilityFlags
	}

	return compatDate, defaultCFCompatibilityFlags(compatDate)
}

// appendSecretTextBindings appends one secret_text binding per secret, in
// sorted key order so the upload payload is deterministic.
func appendSecretTextBindings(bindings []workerBindingUnion, secrets map[string]string) []workerBindingUnion {
	for _, name := range sortedKeys(secrets) {
		bindings = append(bindings, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindSecretText{
			Name: cloudflare.F(name),
			Text: cloudflare.F(secrets[name]),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindSecretTextTypeSecretText),
		})
	}

	return bindings
}

// checkDuplicateWorkerBindingNames detects duplicate binding names before the
// (multi-MB) upload — a collision otherwise surfaces only as an opaque CF API
// error post-upload. Common cause: an .env key (folded in as secret_text)
// shadowing a declared binding or the auto-injected ASSETS bucket.
func checkDuplicateWorkerBindingNames(bindings []workerBindingUnion) error {
	seen := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		name := bindingName(binding)
		if name == "" {
			continue
		}

		if _, dup := seen[name]; dup {
			return fmt.Errorf(
				"%w %q — rename one, or remove the .env key "+
					"that collides with a declared binding or the ASSETS bucket", errDuplicateWorkerBindingName, name)
		}

		seen[name] = struct{}{}
	}

	return nil
}

// applyWorkerScriptControls copies the optional Worker-level settings
// (migrations, placement, CPU limits, tail consumers, logpush) onto meta.
func applyWorkerScriptControls(meta *workers.ScriptUpdateParamsMetadata, cfg *config.CloudflareConfig) {
	if len(cfg.Migrations) > 0 {
		meta.Migrations = cloudflare.F[workers.ScriptUpdateParamsMetadataMigrationsUnion](
			buildMigrations(cfg.Migrations),
		)
	}

	if cfg.Placement != nil && cfg.Placement.Mode != "" {
		meta.Placement = cloudflare.F[workers.ScriptUpdateParamsMetadataPlacementUnion](
			workers.ScriptUpdateParamsMetadataPlacement{
				Mode: cloudflare.F(workers.ScriptUpdateParamsMetadataPlacementMode(cfg.Placement.Mode)),
			},
		)
	}

	if cfg.Limits != nil && cfg.Limits.CPUMs > 0 {
		meta.Limits = cloudflare.F(workers.ScriptUpdateParamsMetadataLimits{
			CPUMs: cloudflare.F(cfg.Limits.CPUMs),
		})
	}

	if len(cfg.TailConsumers) > 0 {
		meta.TailConsumers = cloudflare.F(buildTailConsumers(cfg.TailConsumers))
	}

	if cfg.Logpush != nil {
		meta.Logpush = cloudflare.F(*cfg.Logpush)
	}
}

// buildTailConsumers converts the YAML tail consumer list to SDK params,
// omitting environment and namespace when they are unset.
func buildTailConsumers(tailConsumers []config.CFTailConsumer) []workers.ConsumerScriptParam {
	consumers := make([]workers.ConsumerScriptParam, 0, len(tailConsumers))
	for _, tailConsumer := range tailConsumers {
		consumer := workers.ConsumerScriptParam{
			Service: cloudflare.F(tailConsumer.Service),
		}
		if tailConsumer.Environment != "" {
			consumer.Environment = cloudflare.F(tailConsumer.Environment)
		}

		if tailConsumer.Namespace != "" {
			consumer.Namespace = cloudflare.F(tailConsumer.Namespace)
		}

		consumers = append(consumers, consumer)
	}

	return consumers
}

// validateWorkerCompatibility ensures Cloudflare Worker metadata specifies a
// valid YYYY-MM-DD compatibility_date and enables Node.js compatibility, which
// NextDeploy Worker bundles require for `node:*` imports (`node:crypto`,
// `node:process`, `node:async_hooks`, etc.). Before
// config.CFNodeCompatDefaultDate that takes `nodejs_compat` or
// `nodejs_compat_v2`; from that date on workerd enables it by default.
func validateWorkerCompatibility(compatDate string, flags []string) error {
	_, err := time.Parse(time.DateOnly, compatDate)
	if err != nil {
		return fmt.Errorf("%w %q: expected YYYY-MM-DD format", errInvalidWorkerCompatDate, compatDate)
	}

	hasNodeCompat := config.CFNodeCompatIsDefault(compatDate) ||
		slices.Contains(flags, cfNodeCompatFlag) || slices.Contains(flags, cfNodeCompatV2Flag)
	if !hasNodeCompat {
		return fmt.Errorf(
			"cloudflare compatibility_flags %v %w (required by NextDeploy Worker bundles for node:* built-ins)",
			flags, errWorkerMissingNodeCompat)
	}

	return nil
}

// buildObservability sets up Workers Logs for the script. Logs are ON by
// default (NextDeploy provisions log infra out of the box) — the user must
// explicitly set observability.enabled:false to opt out. head_sampling_rate
// defaults to 1 (100%) and is clamped to [0,1].
func buildObservability(cfg *config.CloudflareConfig) workers.ScriptUpdateParamsMetadataObservability {
	enabled := true
	rate := 1.0

	if cfg != nil && cfg.Observability != nil {
		if cfg.Observability.Enabled != nil {
			enabled = *cfg.Observability.Enabled
		}

		if cfg.Observability.HeadSamplingRate > 0 {
			rate = cfg.Observability.HeadSamplingRate
		}
	}

	rate = min(max(rate, 0), 1)

	return workers.ScriptUpdateParamsMetadataObservability{
		Enabled:          cloudflare.F(enabled),
		HeadSamplingRate: cloudflare.F(rate),
		Logs: cloudflare.F(workers.ScriptUpdateParamsMetadataObservabilityLogs{
			Enabled:        cloudflare.F(enabled),
			InvocationLogs: cloudflare.F(enabled),
		}),
	}
}

// sortedKeys returns secrets's keys in ascending order. Used so binding
// emission (and resulting upload payloads) is deterministic — same secrets
// set produces byte-identical metadata, which keeps content hashes stable.
func sortedKeys(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}

	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}

// bindingName extracts a binding's Name from the request-param union. There's
// no shared accessor on the union, but every kind is a struct (or pointer to
// one) with a `Name param.Field[string]` field whose Value is exported, so
// reflection reads it uniformly across all ~50 kinds. Returns "" for a nil
// union or a kind without a Name field.
func bindingName(union workerBindingUnion) string {
	val := reflect.ValueOf(union)
	if val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return ""
		}

		val = val.Elem()
	}

	if val.Kind() != reflect.Struct {
		return ""
	}

	nameField := val.FieldByName("Name")
	if !nameField.IsValid() || nameField.Kind() != reflect.Struct {
		return ""
	}

	value := nameField.FieldByName("Value")
	if !value.IsValid() || value.Kind() != reflect.String {
		return ""
	}

	return value.String()
}

// workerBindingInputs carries what every per-kind binding builder needs.
type workerBindingInputs struct {
	cfg           *config.CloudflareConfig
	bindings      *config.CFBindings
	defaultBucket string
	resolveRef    refResolver
}

// workerBindingBuilder emits the bindings of one kind from the YAML config.
type workerBindingBuilder func(inputs workerBindingInputs) ([]workerBindingUnion, error)

// workerBindingBuilders lists the per-kind builders in emission order. The
// order is part of the upload payload, so keep it stable.
func workerBindingBuilders() []workerBindingBuilder {
	return []workerBindingBuilder{
		buildR2Bindings,
		buildD1Bindings,
		buildHyperdriveBindings,
		buildQueueProducerBindings,
		buildVectorizeBindings,
		buildAIBindings,
		buildDurableObjectBindings,
		buildKVBindings,
		buildPlainTextBindings,
		buildSecretsStoreBindings,
		buildWorkflowBindings,
		buildImagesBindings,
		buildServiceBindings,
		buildBrowserBindings,
		buildAnalyticsEngineBindings,
		buildDispatchNamespaceBindings,
		buildMTLSCertificateBindings,
		buildRateLimiterBindings,
		buildVersionMetadataBindings,
	}
}

func buildBindings(
	cfg *config.CloudflareConfig, defaultBucket string, resolveRef refResolver,
) ([]workerBindingUnion, error) {
	if resolveRef == nil {
		resolveRef = noResolver
	}

	out := autoAssetsBinding(cfg, defaultBucket)

	if cfg == nil || cfg.Bindings == nil {
		return out, nil
	}

	inputs := workerBindingInputs{
		cfg:           cfg,
		bindings:      cfg.Bindings,
		defaultBucket: defaultBucket,
		resolveRef:    resolveRef,
	}

	for _, build := range workerBindingBuilders() {
		built, err := build(inputs)
		if err != nil {
			return nil, err
		}

		out = append(out, built...)
	}

	return out, nil
}

// autoAssetsBinding returns the auto-injected ASSETS R2 binding pointing at
// defaultBucket, or nil when the user declared their own ASSETS binding or
// there is no default bucket.
func autoAssetsBinding(cfg *config.CloudflareConfig, defaultBucket string) []workerBindingUnion {
	if defaultBucket == "" || declaresAssetsR2Binding(cfg) {
		return nil
	}

	return []workerBindingUnion{
		workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2Bucket{
			Name:       cloudflare.F(defaultR2AssetsBindingName),
			BucketName: cloudflare.F(defaultBucket),
			Type:       cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2BucketTypeR2Bucket),
		},
	}
}

// declaresAssetsR2Binding reports whether cfg declares an R2 binding named ASSETS.
func declaresAssetsR2Binding(cfg *config.CloudflareConfig) bool {
	if cfg == nil || cfg.Bindings == nil {
		return false
	}

	for _, r2Binding := range cfg.Bindings.R2 {
		if r2Binding.Name == defaultR2AssetsBindingName {
			return true
		}
	}

	return false
}

// provisionedBindingRef describes a binding whose target is either an
// explicit ID or a `ref:` that must resolve via ProvisionResources.
type provisionedBindingRef struct {
	kind          string // resolver kind and error prefix, e.g. "d1".
	bindingName   string // the binding's JS variable name.
	explicitID    string // the explicit ID from YAML, if any.
	ref           string // the `ref:` name, if any.
	explicitField string // YAML field to suggest in the error, e.g. "id".
}

// resolveProvisionedBindingRef returns the explicit ID when set, otherwise
// resolves the ref. An unknown ref is an error; no ID and no ref returns "".
func resolveProvisionedBindingRef(resolve refResolver, spec *provisionedBindingRef) (string, error) {
	if spec.explicitID != "" || spec.ref == "" {
		return spec.explicitID, nil
	}

	resolved, ok := resolve(spec.kind, spec.ref)
	if !ok {
		return "", fmt.Errorf(
			"%s binding %q: ref %q %w (run ProvisionResources first, or set %s: explicitly)",
			spec.kind, spec.bindingName, spec.ref, errCFBindingRefNotProvisioned, spec.explicitField)
	}

	return resolved, nil
}

// resolveLenientBindingRef resolves ref via the resolver, falling back to the
// ref itself (treated as a literal resource name) when it is unknown.
func resolveLenientBindingRef(resolve refResolver, kind, ref string) string {
	if resolved, ok := resolve(kind, ref); ok {
		return resolved
	}

	return ref
}

func buildR2Bindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, r2Binding := range inputs.bindings.R2 {
		bucket := r2Binding.Bucket
		if bucket == "" && r2Binding.Ref != "" {
			bucket = resolveLenientBindingRef(inputs.resolveRef, "r2", r2Binding.Ref)
		}

		if bucket == "" {
			bucket = inputs.defaultBucket
		}

		if bucket == "" {
			return nil, fmt.Errorf("r2 binding %q: bucket name %w (no default)", r2Binding.Name, errCFBindingFieldRequired)
		}

		binding := workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2Bucket{
			Name:       cloudflare.F(r2Binding.Name),
			BucketName: cloudflare.F(bucket),
			Type:       cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2BucketTypeR2Bucket),
		}
		// A bucket created in a jurisdiction is only reachable from the Worker
		// when the binding names that jurisdiction too.
		if jurisdiction := declaredR2Jurisdiction(inputs.cfg, bucket); jurisdiction != "" {
			binding.Jurisdiction = cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2BucketJurisdiction(jurisdiction))
		}

		out = append(out, binding)
	}

	return out, nil
}

func buildD1Bindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, d1Binding := range inputs.bindings.D1 {
		databaseID, err := resolveProvisionedBindingRef(inputs.resolveRef, &provisionedBindingRef{
			kind:          "d1",
			bindingName:   d1Binding.Name,
			explicitID:    d1Binding.ID,
			ref:           d1Binding.Ref,
			explicitField: "id",
		})
		if err != nil {
			return nil, err
		}

		if databaseID == "" {
			return nil, fmt.Errorf("d1 binding %q: id or ref %w", d1Binding.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindD1{
			Name: cloudflare.F(d1Binding.Name),
			// The tests and live deploys pin the legacy "id" wire field.
			ID:   cloudflare.F(databaseID), //nolint:staticcheck // SA1019: switching to database_id changes the upload payload.
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindD1TypeD1),
		})
	}

	return out, nil
}

func buildHyperdriveBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, hdBinding := range inputs.bindings.Hyperdrive {
		configID, err := resolveProvisionedBindingRef(inputs.resolveRef, &provisionedBindingRef{
			kind:          bindingRefKindHyperdrive,
			bindingName:   hdBinding.Name,
			explicitID:    hdBinding.ID,
			ref:           hdBinding.Ref,
			explicitField: "id",
		})
		if err != nil {
			return nil, err
		}

		if configID == "" {
			return nil, fmt.Errorf("hyperdrive binding %q: id or ref %w", hdBinding.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindHyperdrive{
			Name: cloudflare.F(hdBinding.Name),
			ID:   cloudflare.F(configID),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindHyperdriveTypeHyperdrive),
		})
	}

	return out, nil
}

// buildQueueProducerBindings emits producer bindings only. Queue consumers
// are NOT bindings — they are Worker-level consumer configuration on a
// separate API surface, so they are deliberately absent from this metadata.
// They ARE registered: wireQueueConsumers → ensureQueueConsumer runs after
// the script upload (the consumer references the script by name, so the
// script must exist first).
func buildQueueProducerBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	if inputs.bindings.Queues == nil {
		return nil, nil
	}

	var out []workerBindingUnion

	for _, producer := range inputs.bindings.Queues.Producers {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindQueue{
			Name:      cloudflare.F(producer.Name),
			QueueName: cloudflare.F(producer.Queue),
			Type:      cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindQueueTypeQueue),
		})
	}

	return out, nil
}

func buildVectorizeBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.Vectorize))

	for _, vec := range inputs.bindings.Vectorize {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindVectorize{
			Name:      cloudflare.F(vec.Name),
			IndexName: cloudflare.F(vec.Index),
			Type:      cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindVectorizeTypeVectorize),
		})
	}

	return out, nil
}

// buildAIBindings emits AI bindings. The AI binding takes only Name + Type.
// AI Gateway routing is a runtime option (env.AI.run(..., { gateway: { id } })),
// not metadata. We keep the YAML field for documentation but don't translate it.
func buildAIBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.AI))

	for _, aiBinding := range inputs.bindings.AI {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAI{
			Name: cloudflare.F(aiBinding.Name),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAITypeAI),
		})
	}

	return out, nil
}

func buildDurableObjectBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.DurableObjects))

	for i := range inputs.bindings.DurableObjects {
		doBinding := &inputs.bindings.DurableObjects[i]

		binding := workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindDurableObjectNamespace{
			Name:      cloudflare.F(doBinding.Name),
			ClassName: cloudflare.F(doBinding.ClassName),
			Type: cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindDurableObjectNamespaceTypeDurableObjectNamespace),
		}
		if doBinding.Script != "" {
			binding.ScriptName = cloudflare.F(doBinding.Script)
		}

		out = append(out, binding)
	}

	return out, nil
}

func buildKVBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, kvBinding := range inputs.bindings.KV {
		namespaceID, err := resolveProvisionedBindingRef(inputs.resolveRef, &provisionedBindingRef{
			kind:          "kv",
			bindingName:   kvBinding.Name,
			explicitID:    kvBinding.NamespaceID,
			ref:           kvBinding.Ref,
			explicitField: "namespace_id",
		})
		if err != nil {
			return nil, err
		}

		if namespaceID == "" {
			return nil, fmt.Errorf("kv binding %q: namespace_id or ref %w", kvBinding.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindKVNamespace{
			Name:        cloudflare.F(kvBinding.Name),
			NamespaceID: cloudflare.F(namespaceID),
			Type:        cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindKVNamespaceTypeKVNamespace),
		})
	}

	return out, nil
}

func buildPlainTextBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.PlainText))

	for _, plain := range inputs.bindings.PlainText {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindPlainText{
			Name: cloudflare.F(plain.Name),
			Text: cloudflare.F(plain.Value),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindPlainTextTypePlainText),
		})
	}

	return out, nil
}

func buildSecretsStoreBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, storeBinding := range inputs.bindings.SecretsStore {
		storeID, err := resolveProvisionedBindingRef(inputs.resolveRef, &provisionedBindingRef{
			kind:          bindingRefKindSecretsStore,
			bindingName:   storeBinding.Name,
			explicitID:    storeBinding.StoreID,
			ref:           storeBinding.Ref,
			explicitField: "store_id",
		})
		if err != nil {
			return nil, err
		}

		if storeID == "" || storeBinding.SecretName == "" {
			return nil, fmt.Errorf("secrets_store binding %q: store_id (or ref) and secret_name are %w",
				storeBinding.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindSecretsStoreSecret{
			Name:       cloudflare.F(storeBinding.Name),
			StoreID:    cloudflare.F(storeID),
			SecretName: cloudflare.F(storeBinding.SecretName),
			Type: cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindSecretsStoreSecretTypeSecretsStoreSecret),
		})
	}

	return out, nil
}

func buildWorkflowBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.Workflows))

	for _, workflow := range inputs.bindings.Workflows {
		binding := workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindWorkflow{
			Name:         cloudflare.F(workflow.Binding),
			WorkflowName: cloudflare.F(workflow.Name),
			ClassName:    cloudflare.F(workflow.ClassName),
			Type:         cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindWorkflowTypeWorkflow),
		}
		if workflow.ScriptName != "" {
			binding.ScriptName = cloudflare.F(workflow.ScriptName)
		}

		out = append(out, binding)
	}

	return out, nil
}

func buildImagesBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.Images))

	for _, img := range inputs.bindings.Images {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindImages{
			Name: cloudflare.F(img.Name),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindImagesTypeImages),
		})
	}

	return out, nil
}

func buildServiceBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.Services))

	for _, svc := range inputs.bindings.Services {
		binding := workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindService{
			Name:    cloudflare.F(svc.Name),
			Service: cloudflare.F(svc.Service),
			Type:    cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindServiceTypeService),
		}
		if svc.Environment != "" {
			binding.Environment = cloudflare.F(svc.Environment)
		}

		if svc.Entrypoint != "" {
			binding.Entrypoint = cloudflare.F(svc.Entrypoint)
		}

		out = append(out, binding)
	}

	return out, nil
}

func buildBrowserBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.Browser))

	for _, browser := range inputs.bindings.Browser {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindBrowser{
			Name: cloudflare.F(browser.Name),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindBrowserTypeBrowser),
		})
	}

	return out, nil
}

func buildAnalyticsEngineBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	out := make([]workerBindingUnion, 0, len(inputs.bindings.AnalyticsEngine))

	for _, engine := range inputs.bindings.AnalyticsEngine {
		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAnalyticsEngine{
			Name:    cloudflare.F(engine.Name),
			Dataset: cloudflare.F(engine.Dataset),
			Type: cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAnalyticsEngineTypeAnalyticsEngine),
		})
	}

	return out, nil
}

func buildDispatchNamespaceBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, dispatch := range inputs.bindings.DispatchNamespaces {
		namespace := dispatch.Namespace
		if namespace == "" && dispatch.Ref != "" {
			namespace = resolveLenientBindingRef(inputs.resolveRef, dispatchNSKind, dispatch.Ref)
		}

		if namespace == "" {
			return nil, fmt.Errorf("dispatch_namespace binding %q: namespace or ref %w",
				dispatch.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindDispatchNamespace{
			Name:      cloudflare.F(dispatch.Name),
			Namespace: cloudflare.F(namespace),
			Type: cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindDispatchNamespaceTypeDispatchNamespace),
		})
	}

	return out, nil
}

func buildMTLSCertificateBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, cert := range inputs.bindings.MTLSCertificates {
		if cert.CertificateID == "" {
			return nil, fmt.Errorf("mtls_certificates binding %q: certificate_id is %w",
				cert.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindMTLSCertificate{
			Name:          cloudflare.F(cert.Name),
			CertificateID: cloudflare.F(cert.CertificateID),
			Type: cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindMTLSCertificateTypeMTLSCertificate),
		})
	}

	return out, nil
}

// validRateLimiterBinding reports whether limiter has a namespace, a positive
// limit, and one of the two periods the runtime supports.
func validRateLimiterBinding(limiter config.CFRateLimiterBinding) bool {
	validPeriod := limiter.Period == cfRateLimitPeriodShort || limiter.Period == cfRateLimitPeriodLong

	return limiter.NamespaceID != "" && limiter.Limit > 0 && validPeriod
}

func buildRateLimiterBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	var out []workerBindingUnion

	for _, limiter := range inputs.bindings.RateLimiters {
		if !validRateLimiterBinding(limiter) {
			return nil, fmt.Errorf(
				"ratelimit binding %q: namespace_id, limit > 0, and period (10 or 60) are %w",
				limiter.Name, errCFBindingFieldRequired)
		}

		out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindRatelimit{
			Name:        cloudflare.F(limiter.Name),
			NamespaceID: cloudflare.F(limiter.NamespaceID),
			Simple: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindRatelimitSimple{
				Limit:  cloudflare.F(float64(limiter.Limit)),
				Period: cloudflare.F(int64(limiter.Period)),
			}),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindRatelimitTypeRatelimit),
		})
	}

	return out, nil
}

func buildVersionMetadataBindings(inputs workerBindingInputs) ([]workerBindingUnion, error) {
	versionMeta := inputs.bindings.VersionMetadata
	if versionMeta == nil || versionMeta.Name == "" {
		return nil, nil
	}

	return []workerBindingUnion{
		workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindVersionMetadata{
			Name: cloudflare.F(versionMeta.Name),
			Type: cloudflare.F(
				workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindVersionMetadataTypeVersionMetadata),
		},
	}, nil
}

// buildMigrations converts the YAML migration list to the SDK multi-step form.
// The last entry's tag becomes new_tag (the latest applied migration). We do
// not set old_tag — the upload then becomes idempotent (CF will skip already-
// applied tags rather than reject the upload). Tag mismatches that the user
// wants enforced are a follow-up.
func buildMigrations(
	migrations []config.CFMigration,
) workers.ScriptUpdateParamsMetadataMigrationsWorkersMultipleStepMigrations {
	steps := make([]workers.MigrationStepParam, 0, len(migrations))
	for i := range migrations {
		steps = append(steps, buildMigrationStep(&migrations[i]))
	}

	out := workers.ScriptUpdateParamsMetadataMigrationsWorkersMultipleStepMigrations{
		Steps: cloudflare.F(steps),
	}
	if len(migrations) > 0 {
		out.NewTag = cloudflare.F(migrations[len(migrations)-1].Tag)
	}

	return out
}

// buildMigrationStep converts one YAML migration to an SDK step, setting only
// the class lists that are non-empty.
func buildMigrationStep(migration *config.CFMigration) workers.MigrationStepParam {
	step := workers.MigrationStepParam{}
	if len(migration.NewSQLiteClasses) > 0 {
		step.NewSqliteClasses = cloudflare.F(migration.NewSQLiteClasses)
	}

	if len(migration.NewClasses) > 0 {
		step.NewClasses = cloudflare.F(migration.NewClasses)
	}

	if len(migration.DeletedClasses) > 0 {
		step.DeletedClasses = cloudflare.F(migration.DeletedClasses)
	}

	if len(migration.RenamedClasses) > 0 {
		renamed := make([]workers.MigrationStepRenamedClassParam, len(migration.RenamedClasses))
		for i, rename := range migration.RenamedClasses {
			renamed[i] = workers.MigrationStepRenamedClassParam{
				From: cloudflare.F(rename.From),
				To:   cloudflare.F(rename.To),
			}
		}

		step.RenamedClasses = cloudflare.F(renamed)
	}

	if len(migration.TransferredClasses) > 0 {
		transferred := make([]workers.MigrationStepTransferredClassParam, len(migration.TransferredClasses))
		for i, transfer := range migration.TransferredClasses {
			transferred[i] = workers.MigrationStepTransferredClassParam{
				From:       cloudflare.F(transfer.From),
				FromScript: cloudflare.F(transfer.FromScript),
				To:         cloudflare.F(transfer.To),
			}
		}

		step.TransferredClasses = cloudflare.F(transferred)
	}

	return step
}

// declaredR2Jurisdiction returns the jurisdiction of the bucket named bucket
// in resources.r2, or "" when it isn't declared there or uses the default.
func declaredR2Jurisdiction(cfg *config.CloudflareConfig, bucket string) string {
	if cfg == nil || cfg.Resources == nil {
		return ""
	}

	for i := range cfg.Resources.R2 {
		if res := &cfg.Resources.R2[i]; res.Name == bucket {
			return r2Jurisdiction(res.Jurisdiction)
		}
	}

	return ""
}
