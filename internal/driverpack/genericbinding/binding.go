// Package genericbinding makes generic-kernel production registrations
// statically distinguishable from legacy reflected drivers.
package genericbinding

import restate "github.com/restatedev/sdk-go"

type driver interface {
	ServiceName() string
	GenericLifecycle()
}

type definition struct {
	restate.ServiceDefinition
}

func (definition) GenericLifecycleBinding() {}

// Reflect only accepts a generic lifecycle driver and preserves a marker on
// the returned definition for inventory conformance tests.
func Reflect(value driver, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	reflected := restate.Reflect(value, opts...)
	// State-creating and destructive handlers must pass through Core so account
	// scoping, ownership, policy, and deployment state cannot be bypassed through
	// public ingress. Internal service calls remain valid.
	for _, handler := range []string{"Provision", "Import", "Delete", "ClearState"} {
		reflected.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition{ServiceDefinition: reflected}
}
