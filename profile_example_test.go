package spanemuboost_test

import (
	"context"
	"fmt"

	"github.com/apstndb/spanemuboost"
)

func ExampleRuntimeProfile_Run() {
	ctx := context.Background()
	profile := spanemuboost.RuntimeProfile{Backend: spanemuboost.BackendEmulator}
	rt, err := profile.Run(ctx, spanemuboost.EnableInstanceAutoConfigOnly())
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := rt.Close(); err != nil {
			panic(err)
		}
	}()

	db, err := spanemuboost.OpenDatabase(ctx, rt, spanemuboost.DatabaseSpec{
		Mode: spanemuboost.TemporaryDatabase,
	})
	if err != nil {
		panic(err)
	}
	if err := db.Close(); err != nil {
		panic(err)
	}
	fmt.Println("temporary database closed")
	// Output: temporary database closed
}
