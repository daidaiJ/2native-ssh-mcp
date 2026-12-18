package manager

import (
	"fmt"
	"strings"
)

// bastionGuidance is appended to results/errors whose text carries an
// interactive bastion refusal marker.
const bastionGuidance = `The remote side returned an interactive bastion refusal marker. This exec/SFTP channel cannot pass through an asset-selection menu: use a connection with "transportMode": "shell" and an appropriate "commandTemplate", or ask the operator to open the host in an interactive terminal to select the asset. Do not retry blindly or assume the command ran.`

var bastionMarkers = []string{
	"no pty requested",
	"please select one of the assets",
	"please select an asset",
}

// BastionGuidance returns the actionable guidance when text matches a known
// interactive bastion refusal marker, otherwise an empty string.
func BastionGuidance(text string) string {
	if text == "" {
		return ""
	}
	lower := strings.ToLower(text)
	for _, marker := range bastionMarkers {
		if strings.Contains(lower, marker) {
			return fmt.Sprintf("%s Matched marker: %q.", bastionGuidance, marker)
		}
	}
	return ""
}
