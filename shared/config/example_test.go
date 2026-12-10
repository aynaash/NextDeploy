package config_test

import (
	"errors"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// ExampleValidateAppName shows the rule for app.name and the fix the error
// suggests: SlugifyAppName turns a domain or a display name into a valid
// slug.
func ExampleValidateAppName() {
	for _, name := range []string{"shop-web", "Shop Web", "shop.example.com", "ab"} {
		err := config.ValidateAppName(name)
		fmt.Printf("%-18q valid=%-5v suggestion=%q\n",
			name, !errors.Is(err, config.ErrInvalidAppName), config.SlugifyAppName(name))
	}
	// Output:
	// "shop-web"         valid=true  suggestion="shop-web"
	// "Shop Web"         valid=false suggestion="shop-web"
	// "shop.example.com" valid=false suggestion="shop-example-com"
	// "ab"               valid=false suggestion="my-app"
}

// ExampleDeploymentConfig_Batch shows the fleet defaults: the accessors are
// safe on a config with no deployment block at all.
func ExampleDeploymentConfig_Batch() {
	var unset *config.DeploymentConfig

	fmt.Println(unset.Batch(), unset.Failure(), unset.Health() == "")

	set := &config.DeploymentConfig{BatchSize: 2, OnFailure: "", SharedCache: "", HealthPath: "/api/health"}
	fmt.Println(set.Batch(), set.Failure(), set.Health())
	// Output:
	// 1 rollback_fleet true
	// 2 rollback_fleet /api/health
}

// ExampleLambdaRuntimeAdvice compares a pinned Lambda runtime with the
// newest one NextDeploy is tested on. The latest, an unset value or a
// runtime it cannot judge gets no advice; anything older gets an OUTDATED
// warning, louder once AWS has deprecated it.
func ExampleLambdaRuntimeAdvice() {
	for _, runtime := range []string{config.LatestLambdaNodeRuntime, "", "python3.13", "nodejs24.x", "nodejs18.x"} {
		advice := config.LambdaRuntimeAdvice(runtime)
		fmt.Printf("%-12q outdated=%-5v deprecated=%v\n",
			runtime, advice != "", strings.Contains(advice, "DEPRECATED"))
	}
	// Output:
	// "nodejs26.x" outdated=false deprecated=false
	// ""           outdated=false deprecated=false
	// "python3.13" outdated=false deprecated=false
	// "nodejs24.x" outdated=true  deprecated=false
	// "nodejs18.x" outdated=true  deprecated=true
}
