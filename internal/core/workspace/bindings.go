package workspace

import restate "github.com/restatedev/sdk-go"

// IndexDefinition exposes workspace listing while reserving index maintenance
// for WorkspaceService Configure/Delete calls.
func IndexDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(WorkspaceIndex{}, opts...)
	for _, handler := range []string{"Register", "Deregister"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}
