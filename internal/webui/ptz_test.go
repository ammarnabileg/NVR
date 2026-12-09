//go:build windows

package webui

import "testing"

func TestIsPTZModel(t *testing.T) {
	for m, want := range map[string]bool{"DS-2DE4425IW-DE": true, "DS-2DF8442IXS-AEL": true, "iDS-2DF8C440IXS": true, "ds-2dy9240x": true,
		"DS-2CD2143G2-I": false, "DS-2CE16D0T": false, "": false, "DS-9664NI-I16": false} {
		if isPTZModel(m) != want {
			t.Fatal(m)
		}
	}
}
