package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newVersionCmd(app *App) *cobra.Command {
	var showLicense bool

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showLicense {
				_, err := fmt.Fprint(cmd.OutOrStdout(), app.Build.License)
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "siphon %s\n", app.Build.Version)
			return err
		},
	}
	cmd.Flags().BoolVar(&showLicense, "license", false, "print the full license text")
	return cmd
}
