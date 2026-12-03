package cmd

import (
	"context"
	"errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"strings"
	"testing"
)

func TestSchemaReadOutcomes(t *testing.T) {
	for _, success := range []bool{true, false} {
		var out strings.Builder
		calls := 0
		err := schemaReadOutcomes(context.Background(), &out, func(ctx context.Context, name string) error {
			calls++
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("missing deadline")
			}
			if success {
				return nil
			}
			switch calls {
			case 1:
				return apierrors.NewForbidden(schema.GroupResource{}, name, errors.New("private detail"))
			case 2:
				return nil
			default:
				return errors.New("private detail")
			}
		})
		want := "devices.fleet.datumapis.com read\ncables.fleet.datumapis.com read\npowerfeeds.fleet.datumapis.com read\n"
		if !success {
			want = "devices.fleet.datumapis.com forbidden\ncables.fleet.datumapis.com read\npowerfeeds.fleet.datumapis.com unknown\n"
		}
		if calls != 3 || out.String() != want || (err == nil) != success {
			t.Fatalf("unexpected result: %d %q %v", calls, out.String(), err)
		}
	}
}
