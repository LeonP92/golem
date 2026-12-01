package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

// Decision: GET /api/shems serializes db.Shem straight to the dashboard; the
// bcrypt hash is not exploitable but there is no reason to ship credential
// material to a browser.
func TestShemJSONOmitsAPIKeyHash(t *testing.T) {
	shem := db.Shem{ID: 1, Name: "shemA",
		APIKeyHash: "$2a$10$bFAAxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
		Repos:      "[]", Status: "online"}

	encoded, err := json.Marshal(shem)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	got := string(encoded)
	if strings.Contains(got, "APIKeyHash") {
		t.Errorf("serialized shem still carries the APIKeyHash field: %s", got)
	}
	if strings.Contains(got, shem.APIKeyHash) {
		t.Errorf("serialized shem leaks the api key hash value: %s", got)
	}
	for _, want := range []string{`"Name":"shemA"`, `"Status":"online"`} {
		if !strings.Contains(got, want) {
			t.Errorf("serialized shem lost %s: %s", want, got)
		}
	}
}
