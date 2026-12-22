package operation

import (
	"fmt"
	"regexp"
	"strings"
)

// segmentPattern constrains every identifier segment the pipeline persists:
// operation keys, step ids, fact names and requirement ids. Lowercase only, so
// that two steps cannot differ by case alone in a journal an operator reads.
var segmentPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// OperationKey names a business action as `{module}.{resource}.{action}`,
// e.g. "payables.invoice.process". It is the planning unit: steps declare
// which operation keys they join, and an operation instance records the key
// it was accepted under.
type OperationKey string

// Module returns the first segment of the key, or "" if the key is malformed.
func (k OperationKey) Module() string {
	parts := strings.Split(string(k), ".")
	if len(parts) != 3 {
		return ""
	}
	return parts[0]
}

// Validate reports whether the key has the required three-segment shape.
func (k OperationKey) Validate() error {
	parts := strings.Split(string(k), ".")
	if len(parts) != 3 {
		return fmt.Errorf(
			"operation: key %q must be {module}.{resource}.{action}, got %d segment(s)",
			string(k), len(parts),
		)
	}
	for _, p := range parts {
		if !segmentPattern.MatchString(p) {
			return fmt.Errorf(
				"operation: key %q has invalid segment %q (want %s)",
				string(k), p, segmentPattern.String(),
			)
		}
	}
	return nil
}

func (k OperationKey) String() string { return string(k) }

// validateStepID checks a step id's `{module}.{name}` shape. Step ids are
// globally unique and appear in fact namespaces, so they are held to the same
// character rules as operation keys.
func validateStepID(id string) error {
	parts := strings.Split(id, ".")
	if len(parts) != 2 {
		return fmt.Errorf(
			"operation: step id %q must be {module}.{name}, got %d segment(s)",
			id, len(parts),
		)
	}
	for _, p := range parts {
		if !segmentPattern.MatchString(p) {
			return fmt.Errorf(
				"operation: step id %q has invalid segment %q (want %s)",
				id, p, segmentPattern.String(),
			)
		}
	}
	return nil
}
