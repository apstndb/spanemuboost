package spanemuboost_test

import (
	"context"
	"fmt"

	"cloud.google.com/go/spanner"
	"github.com/apstndb/spanemuboost"
)

func ExampleOpenDatabase() {
	ctx := context.Background()
	emu, err := spanemuboost.RunEmulator(ctx, spanemuboost.EnableInstanceAutoConfigOnly())
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := emu.Close(); err != nil {
			panic(err)
		}
	}()

	db, err := spanemuboost.OpenDatabase(ctx, emu, spanemuboost.DatabaseSpec{
		Mode: spanemuboost.TemporaryDatabase,
		DDLs: []string{"CREATE TABLE records (id INT64 NOT NULL) PRIMARY KEY (id)"},
		DMLs: []spanner.Statement{spanner.NewStatement("INSERT INTO records (id) VALUES (7)")},
	})
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			panic(err)
		}
	}()

	// Closing the first client leaves the seeded database available.
	first, err := db.OpenClients(ctx, nil)
	if err != nil {
		panic(err)
	}
	if err := first.Close(); err != nil {
		panic(err)
	}
	second, err := db.OpenClients(ctx, nil)
	if err != nil {
		panic(err)
	}
	// The fixture closes any remaining clients before dropping the database.
	row, err := second.Client.Single().ReadRow(ctx, "records", spanner.Key{int64(7)}, []string{"id"})
	if err != nil {
		panic(err)
	}
	var id int64
	if err := row.Column(0, &id); err != nil {
		panic(err)
	}
	fmt.Println(id)
	// Output: 7
}
