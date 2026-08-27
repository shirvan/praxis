package authservice

import restate "github.com/restatedev/sdk-go"

// Definition builds the production AuthService binding. Credential-bearing
// responses are available to registered Praxis services but never through the
// public Restate ingress. Account configuration and redacted status remain
// operator-facing control-plane operations.
func Definition(service *AuthService, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(service, opts...)
	for _, handler := range []string{"GetCredentials", "RefreshCredentials"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}
