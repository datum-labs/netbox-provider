package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.miloapis.com/netbox-provider/internal/config"
	"go.miloapis.com/netbox-provider/internal/controller"
	"go.miloapis.com/netbox-provider/internal/fleet"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func newSharedObserveCommand() *cobra.Command {
	var path, fleetPin string
	var pins controller.ObservePins
	cmd := &cobra.Command{Use: "observe-shared-physical", Short: "Plan physical changes for the pinned sites of one Create source without writes", Args: cobra.NoArgs, SilenceUsage: true, RunE: func(cmd *cobra.Command, _ []string) error {
		data, err := os.ReadFile(path)
		var operator config.NetBoxSourceOperator
		if err != nil || runtime.DecodeInto(codecs.UniversalDecoder(), data, &operator) != nil || operator.Fleet.KubeconfigPath == "" {
			return errors.New("mounted operator configuration with explicit Fleet credentials required")
		}
		localCfg, err := operator.RestConfig()
		if err != nil {
			return errors.New("operator client configuration unavailable")
		}
		remoteCfg, err := operator.FleetRestConfig()
		if err != nil {
			return errors.New("cannot load Fleet client configuration")
		}
		schema, err := fleet.NewProjectSchema(remoteCfg)
		if err != nil {
			return err
		}
		if err = schema.Qualify(cmd.Context(), fleetPin); err != nil {
			return err
		}
		local, err := client.New(localCfg, client.Options{Scheme: scheme})
		if err != nil {
			return errors.New("operator reader unavailable")
		}
		remote, err := client.New(remoteCfg, client.Options{})
		if err != nil {
			return errors.New("cannot initialize Fleet reader")
		}
		summary, err := controller.ObserveShared(cmd.Context(), local, remote, pins, schema)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Observe only: creates=%d updates=%d unchanged=%d quarantined=%d unresolved=%d nonCandidates=%d retained=%d writes=0\n", summary.Creates, summary.Updates, summary.Unchanged, summary.Quarantined, summary.Unresolved, summary.NonCandidates, summary.Retained)
		return err
	}}
	flags := cmd.Flags()
	flags.StringVar(&path, "config", "", "Mounted operator configuration")
	flags.StringVar(&pins.Source.Namespace, "namespace", "", "Source namespace")
	flags.StringVar(&pins.Source.Name, "source", "", "Source name")
	flags.StringVar(&pins.UID, "source-uid", "", "Reviewed source UID")
	flags.StringVar(&pins.System, "source-id", "", "Reviewed source identity")
	flags.StringVar(&pins.URL, "source-url", "", "Reviewed installation URL")
	flags.StringVar(&pins.Target, "target-namespace", "", "Reviewed Fleet namespace")
	flags.Int64SliceVar(&pins.Sites, "site-ids", nil, "Every reviewed site ID of the source scope (1 to 64), comma-separated")
	flags.StringVar(&pins.Revision, "mapping-revision", "", "Reviewed mapping revision")
	flags.StringVar(&pins.Schema, "source-schema", "", "Reviewed NetBox schema SHA256")
	flags.StringVar(&fleetPin, "fleet-schema", "", "Reviewed project OpenAPI SHA256")
	return cmd
}
