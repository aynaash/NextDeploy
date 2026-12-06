package cloudflare

import (
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// The builders below return config values with only their identifying field
// set, so tests stay readable without listing every field of large structs.

func planTestD1(name string) config.CFD1Resource {
	var decl config.CFD1Resource

	decl.Name = name

	return decl
}

func planTestKV(name string) config.CFKVResource {
	var decl config.CFKVResource

	decl.Name = name

	return decl
}

func planTestHyperdrive(name string) config.CFHyperdriveResource {
	var decl config.CFHyperdriveResource

	decl.Name = name

	return decl
}

func planTestQueue(name string) config.CFQueueResource {
	var decl config.CFQueueResource

	decl.Name = name

	return decl
}

func planTestAIGateway(slug string) config.CFAIGatewayResource {
	var decl config.CFAIGatewayResource

	decl.Slug = slug

	return decl
}

func planTestR2(name string) config.CFR2Resource {
	var decl config.CFR2Resource

	decl.Name = name

	return decl
}

func planTestConsumer(queue, deadLetterQueue string) config.CFQueueConsumer {
	var consumer config.CFQueueConsumer

	consumer.Queue = queue
	consumer.DeadLetterQueue = deadLetterQueue

	return consumer
}

// newPlanTestVectorizeNamed is newPlanTestVectorize with a cosine metric and
// a custom index name.
func newPlanTestVectorizeNamed(name string, dims int) *config.CFVectorizeResource {
	decl := newPlanTestVectorize(dims, "cosine")
	decl.Name = name

	return decl
}

func planTestRecord(recID string) cfstate.Record {
	var rec cfstate.Record

	rec.ID = recID

	return rec
}
