package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"
	"go.miloapis.com/netbox-provider/internal/config"
	"go.miloapis.com/netbox-provider/internal/fleet"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

func newSchemaAccessCommand() *cobra.Command {
	var configPath string
	var project bool
	command := &cobra.Command{Use: "check-schema-access", Short: "Check Fleet schema GET access without running the operator", Args: cobra.NoArgs, SilenceUsage: true, RunE: func(command *cobra.Command, args []string) error {
		data, err := os.ReadFile(configPath)
		if err != nil {
			return errors.New("cannot read operator configuration")
		}
		var operator config.NetBoxSourceOperator
		if runtime.DecodeInto(codecs.UniversalDecoder(), data, &operator) != nil || operator.Fleet.KubeconfigPath == "" {
			return errors.New("explicit Fleet kubeconfig required in operator configuration")
		}
		cfg, err := operator.FleetRestConfig()
		if err != nil {
			return errors.New("cannot load Fleet client configuration")
		}
		if project || operator.Fleet.PhysicalFleetSchemaMode == fleet.ProjectOpenAPIV3 {
			reader, err := fleet.NewProjectSchema(cfg)
			if err != nil {
				return err
			}
			pin := operator.Fleet.PhysicalFleetSchemaSHA256
			if pin == "" {
				pin = fleet.ReviewedProjectSchema
			}
			if err := reader.Qualify(command.Context(), pin); err != nil {
				return err
			}
			_, err = fmt.Fprintln(command.OutOrStdout(), "Device Cable PowerFeed: project OpenAPI qualified")
			return err
		}
		if operator.Fleet.PhysicalFleetSchemaMode != "" && operator.Fleet.PhysicalFleetSchemaMode != "CRD" {
			return errors.New("unsupported physical Fleet schema mode")
		}
		remote, err := dynamic.NewForConfig(cfg)
		if err != nil {
			return errors.New("cannot initialize Fleet client")
		}
		resources := remote.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
		return schemaReadOutcomes(command.Context(), command.OutOrStdout(), func(ctx context.Context, name string) error {
			_, err := resources.Get(ctx, name, metav1.GetOptions{})
			return err
		})
	}}
	command.Flags().StringVar(&configPath, "config", "", "Mounted operator configuration file")
	command.Flags().BoolVar(&project, "project-openapi-v3", false, "Qualify the reviewed Fleet project OpenAPI schema instead of checking CRD access")
	return command
}

func schemaReadOutcomes(ctx context.Context, out io.Writer, get func(context.Context, string) error) error {
	complete := true
	for _, plural := range []string{"devices", "cables", "powerfeeds"} {
		name := plural + "." + fleet.Group
		request, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := get(request, name)
		cancel()
		result := "read"
		if err != nil {
			complete = false
			switch {
			case apierrors.IsForbidden(err):
				result = "forbidden"
			case apierrors.IsUnauthorized(err):
				result = "unauthenticated"
			case apierrors.IsNotFound(err):
				result = "not-found"
			default:
				result = "unknown"
			}
		}
		if _, err := fmt.Fprintf(out, "%s %s\n", name, result); err != nil {
			return err
		}
	}
	if !complete {
		return errors.New("one or more Fleet schema GETs did not succeed")
	}
	return nil
}
