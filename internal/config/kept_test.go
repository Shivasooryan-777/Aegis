package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The default was chosen with trials, see docs/DESIGN.md section 3.3. The file
// is read without Load, which would fill in the default if the line were missing.
func TestThreePlacesKeptByDefault(t *testing.T) {
	if got := Default().PlacesKeptForChat; got != 3 {
		t.Errorf("the default is %d, want 3", got)
	}
	text, err := os.ReadFile(filepath.Join("..", "..", "aegis.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var example struct {
		Kept *int `json:"places_kept_for_chat"` // stays nil if the line is missing
	}
	if err := json.Unmarshal(text, &example); err != nil {
		t.Fatal(err)
	}
	if example.Kept == nil || *example.Kept != 3 {
		t.Error("aegis.example.json does not set places_kept_for_chat to 3")
	}
}
