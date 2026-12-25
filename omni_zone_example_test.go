package spanemuboost_test

import (
	"context"
	"log"

	"github.com/apstndb/spanemuboost"
)

func ExampleAddOmniNonRoot() {
	ctx := context.Background()
	root, err := spanemuboost.RunWithClients(ctx, spanemuboost.BackendOmni,
		spanemuboost.WithOmniSingleZone(), spanemuboost.WithRandomDatabaseID(),
		spanemuboost.WithSetupDDLs([]string{"CREATE TABLE T (K INT64 NOT NULL) PRIMARY KEY (K)"}),
		spanemuboost.WithSetupRawDMLs([]string{"INSERT INTO T (K) VALUES (1)"}),
	)
	if err != nil {
		log.Print(err)
		return
	}
	defer func() {
		if err := root.Close(); err != nil {
			log.Print(err)
		}
	}()

	// Take a baseline through root.Client before changing the topology.
	peer, err := spanemuboost.AddOmniNonRoot(ctx, root.Runtime())
	if err != nil {
		log.Print(err)
		return
	}
	clients, err := spanemuboost.OpenClients(ctx, peer)
	if err != nil {
		log.Print(err)
		return
	}
	defer func() {
		if err := clients.Close(); err != nil {
			log.Print(err)
		}
	}()
	// Compare root.Client and clients.Client on the same database.
}
