package cloudflare

// Resource kinds as they appear in the "kind:name" keys of the provisioned
// map and in cfstate records. These strings are persisted in the encrypted
// state manifest, so their values must never change.
const (
	cfResourceKindR2                = "r2"
	cfResourceKindD1                = "d1"
	cfResourceKindKV                = "kv"
	cfResourceKindHyperdrive        = "hyperdrive"
	cfResourceKindQueue             = "queue"
	cfResourceKindQueueConsumer     = "queue_consumer"
	cfResourceKindVectorize         = "vectorize"
	cfResourceKindAIGateway         = "ai_gateway"
	cfResourceKindSecretsStore      = "secrets_store"
	cfResourceKindDispatchNamespace = "dispatch_namespace"
	cfResourceKindWorkflow          = "workflow"
)
