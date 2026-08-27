package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/shirvan/praxis/pkg/types"
)

const testAWSAccountID = "123456789012"

func withResourceKeyResolution(t *testing.T, next http.HandlerFunc) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/PraxisCommandService/ResolveResourceKey" {
			next(w, r)
			return
		}
		var req types.ResolveResourceKeyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode resource key request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.ResolveResourceKeyResponse{Key: testAWSAccountID + "~" + req.Key})
	}
}

// executeCmd runs a cobra command tree with the given args, capturing stdout
// and stderr. Returns the combined output and any error.
func executeCmd(t *testing.T, args []string, endpoint string) (stdout, stderr string, err error) {
	t.Helper()
	root := NewRootCmd()

	var outBuf, errBuf bytes.Buffer
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)

	// Inject the fake endpoint.
	allArgs := append([]string{"--endpoint", endpoint, "--plain"}, args...)
	root.SetArgs(allArgs)

	err = root.Execute()
	return outBuf.String(), errBuf.String(), err
}
