package main

import (
	"encoding/json"
	"encoding/json/jsontext"
	"flag"
	"fmt"
	"io"
	"os"
	strictjson "sigs.k8s.io/json"

	"go.miloapis.com/netbox-provider/internal/powerobserve"
)

func main() {
	schema := flag.String("schema-sha256", "", "reviewed schema digest")
	projection := flag.String("projection-sha256", "", "reviewed projection digest")
	flag.Parse()
	var scope powerobserve.Scope
	const maxObservationBytes = 32 << 20
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxObservationBytes+1))
	if err != nil || len(data) > maxObservationBytes || !decodeScope(data, &scope) {
		fmt.Fprintln(os.Stderr, "invalid observer input")
		os.Exit(2)
	}
	result := powerobserve.Plan(powerobserve.Profile{Version: "4.4.0", SchemaSHA256: *schema, ProjectionSHA256: *projection}, scope)
	if err := json.NewEncoder(os.Stdout).Encode(struct {
		Complete bool
		Reason   string
		Counts   map[string]int
	}{result.Complete, result.Reason, result.Counts()}); err != nil || !result.Complete {
		os.Exit(1)
	}
}

func decodeScope(data []byte, scope *powerobserve.Scope) bool {
	if !jsontext.Value(data).IsValid() {
		return false
	}
	violations, err := strictjson.UnmarshalStrict(data, scope)
	return err == nil && len(violations) == 0
}
