package registry

import restate "github.com/restatedev/sdk-go"

// TemplateIndexDefinition exposes template listing while reserving index
// maintenance for TemplateRegistry Register/Delete calls.
func TemplateIndexDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(TemplateIndex{}, opts...)
	for _, handler := range []string{"Upsert", "Remove"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}
