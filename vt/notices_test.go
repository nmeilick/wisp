package vt_test

import (
	"embed"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/vt"
)

// thirdParty holds every file in third_party, whatever its name, so the check below does not depend on the source
// tree being present where the test binary runs.
//
//go:embed third_party
var thirdParty embed.FS

// TestNoticesCarryEveryThirdPartyFile checks that every file in third_party reaches Notices in full, so a notice
// added there cannot be left out of what host programs ship, and that the licenses uucode refers to are there.
func TestNoticesCarryEveryThirdPartyFile(t *testing.T) {
	text := vt.Notices()
	for _, want := range []string{"Bjoern Hoehrmann", "UNICODE LICENSE V3"} {
		if !strings.Contains(text, want) {
			t.Errorf("Notices lacks the license of %q, which uucode refers to", want)
		}
	}
	entries, err := thirdParty.ReadDir("third_party")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := thirdParty.ReadFile("third_party/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "==> "+e.Name()+" <==\n\n"+string(data)) {
			t.Errorf("Notices lacks %s", e.Name())
		}
	}
}
