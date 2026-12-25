package spanemuboost_test

import (
	"context"
	"log"

	"github.com/apstndb/spanemuboost"
)

func ExampleSetOmniCPULimit() {
	ctx := context.Background()
	env, err := spanemuboost.RunWithClients(ctx, spanemuboost.BackendOmni,
		spanemuboost.WithRandomDatabaseID(),
		spanemuboost.WithSetupDDLs([]string{"CREATE TABLE T (K INT64 NOT NULL) PRIMARY KEY (K)"}),
		spanemuboost.WithSetupRawDMLs([]string{"INSERT INTO T (K) VALUES (1)"}),
	)
	if err != nil {
		log.Print(err)
		return
	}
	defer func() {
		if err := env.Close(); err != nil {
			log.Print(err)
		}
	}()

	// Leave startup and seeding uncapped. Use the same server and clients
	// throughout the measurement, then remove the quota.
	if err := spanemuboost.SetOmniCPULimit(ctx, env.Runtime(), 500); err != nil {
		log.Print(err)
		return
	}
	// Run the workload through env.Client here.
	if err := spanemuboost.SetOmniCPULimit(ctx, env.Runtime(), 0); err != nil {
		log.Print(err)
	}
}
