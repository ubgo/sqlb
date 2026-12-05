package vet

import "testing"

// TestDescribeDefault_NamesNoDefaultNone pins how a finding prints a default:
// no default, or NULL, reads "none", and any other text is printed as it is.
func TestDescribeDefault_NamesNoDefaultNone(t *testing.T) {
	if describeDefault("") != "none" || describeDefault("NULL") != "none" || describeDefault("'x'") != "'x'" {
		t.Error("describeDefault")
	}
}
