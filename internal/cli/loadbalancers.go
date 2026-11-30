package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func addLoadBalancerCommands(root *cobra.Command) {
	parent := &cobra.Command{Use: "load-balancers", Short: "Inspect the HTTP load balancers created for Ingresses"}
	parent.AddCommand(&cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		lbs, err := client(cmd).LoadBalancers(cmd.Context())
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "NAME\tCLUSTER\tINGRESS\tADDRESS\tLOCAL_ENDPOINT\tRULES\tSTATUS")
		for _, lb := range lbs {
			status := lb.Status
			if lb.Error != "" {
				status += ": " + lb.Error
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", lb.Name, lb.Cluster, lb.Ingress, orDash(lb.Address), orDash(lb.LocalEndpoint), lb.Rules, status)
		}
		return w.Flush()
	}})
	root.AddCommand(parent)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
