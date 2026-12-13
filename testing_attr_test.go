package spanemuboost

import (
	"slices"
	"testing"
)

type recordingTB struct {
	testing.TB
	attrs [][2]string
}

func (tb *recordingTB) Attr(key, value string) {
	tb.attrs = append(tb.attrs, [2]string{key, value})
	tb.TB.Attr(key, value)
}

func TestSetupAttributes(t *testing.T) {
	tb := &recordingTB{TB: t}
	rt := Setup(tb, BackendEmulator, EnableInstanceAutoConfigOnly())
	clients := SetupClients(tb, rt, EnableDatabaseAutoConfigOnly(), WithRandomDatabaseID())
	want := [][2]string{
		{"spanemuboost.uri", rt.URI()},
		{"spanemuboost.database_id", clients.DatabaseID},
	}
	if clients.DatabaseID == "" || !slices.Equal(tb.attrs, want) {
		t.Fatalf("attributes = %v, want %v", tb.attrs, want)
	}
}

func TestSetupWithClientsAttributes(t *testing.T) {
	tb := &recordingTB{TB: t}
	env := SetupWithClients(tb, BackendEmulator, WithDatabaseID("attribute-test"))
	want := [][2]string{
		{"spanemuboost.uri", env.Runtime().URI()},
		{"spanemuboost.database_id", "attribute-test"},
	}
	if !slices.Equal(tb.attrs, want) {
		t.Fatalf("attributes = %v, want %v", tb.attrs, want)
	}
}
