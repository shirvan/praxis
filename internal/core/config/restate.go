package config

import "github.com/restatedev/sdk-go/server"

// NewRestateServer applies the shared request-authentication boundary used by
// Core and every driver pack.
func NewRestateServer(cfg Config) *server.Restate {
	srv := server.NewRestate()
	if len(cfg.RestateIdentityKeys) > 0 {
		srv.WithIdentityV1(cfg.RestateIdentityKeys...)
	}
	return srv
}
