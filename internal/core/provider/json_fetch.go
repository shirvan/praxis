package provider

import (
	"encoding/json"

	restate "github.com/restatedev/sdk-go"
)

// fetchJSONMap reads driver JSON outputs for readiness adapters. It is kept
// independent of apply-time observation, which belongs to the generic driver
// kernel during Provision.
func fetchJSONMap(ctx restate.Context, serviceName, key, handler string) (map[string]any, error) {
	raw, err := restate.Object[json.RawMessage](ctx, serviceName, key, handler).Request(restate.Void{})
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}
