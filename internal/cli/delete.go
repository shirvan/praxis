package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/shirvan/praxis/pkg/types"
)

// newDeleteCmd builds the `praxis delete` subcommand.
//
// Delete supports Deployment teardown (with --wait, --rollback), and deletion
// of meta-resources: workspaces, templates, and sinks.
//
// Usage:
//
//	praxis delete Deployment/my-webapp --yes
//	praxis delete workspace/staging
//	praxis delete template/webapp
//	praxis delete sink/my-hook
func newDeleteCmd(flags *rootFlags) *cobra.Command {
	var (
		yes         bool
		wait        bool
		rollback    bool
		force       bool
		orphan      bool
		parallelism int
		timeout     time.Duration
	)

	cmd := &cobra.Command{
		Use:   "delete <Kind>/<Key>",
		Short: "Delete a resource",
		Long: `Delete removes a resource from Praxis.

For deployments, it initiates an asynchronous teardown of all resources in
reverse dependency order:

    praxis delete Deployment/my-webapp --yes
    praxis delete Deployment/my-webapp --yes --wait

For standalone imported cloud resources, it uses the ownership-safe delete
path. Resources attached to a deployment must be removed through that
deployment's template or deployment delete flow:

    praxis delete S3Bucket/my-bucket --yes
    praxis delete EC2Instance/us-east-1~web-server --yes

For meta-resources, it removes the configuration:

    praxis delete workspace/staging
    praxis delete template/webapp
    praxis delete sink/my-hook

Use --yes / -y to skip the confirmation prompt.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			renderer := flags.renderer()
			kind, key, err := parseKindKey(args[0])
			if err != nil {
				return err
			}

			ctx := cmd.Context()
			switch kind {
			case "Deployment":
				return deleteDeployment(ctx, flags, renderer, key, yes, wait, rollback, force, orphan, parallelism, timeout)
			case "workspace":
				return deleteWorkspace(ctx, flags, key)
			case "template":
				return deleteTemplate(ctx, flags, key)
			case "sink":
				return deleteSink(ctx, flags, key)
			default:
				// Cloud resource deletion (e.g. S3Bucket/my-bucket)
				return deleteResource(ctx, flags, kind, key, yes)
			}
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation prompt")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for deletion to complete")
	cmd.Flags().BoolVar(&rollback, "rollback", false, "Delete only resources proven ready by the event store for a failed or cancelled deployment")
	cmd.Flags().BoolVar(&force, "force", false, "Override lifecycle.preventDestroy protection on resources")
	cmd.Flags().BoolVar(&orphan, "orphan", false, "Leave resources running and remove them from the deployment when supported")
	cmd.Flags().IntVar(&parallelism, "parallelism", 0, "Maximum number of concurrent delete operations (0 = unlimited)")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "Maximum time to wait for completion (0 for no limit)")
	cmd.Flags().StringVar(&flags.account, "account", flags.account, "AWS account name for direct resource deletion (env: PRAXIS_ACCOUNT)")

	return cmd
}

// deleteDeployment handles the Deployment teardown flow.
func deleteDeployment(ctx context.Context, flags *rootFlags, renderer *Renderer, key string, yes, wait, rollback, force, orphan bool, parallelism int, timeout time.Duration) error {
	client := flags.newClient()
	jsonOut := flags.outputFormat() == OutputJSON

	// Fetch the current deployment state to show a destroy plan before
	// prompting for confirmation. This mirrors Terraform's plan-before-destroy
	// behavior: users see exactly what will be removed before committing.
	if !rollback {
		detail, err := client.GetDeployment(ctx, key)
		if err != nil {
			return err
		}
		if detail == nil {
			return fmt.Errorf("deployment %q not found", key)
		}
		if !jsonOut {
			printDestroyPlan(renderer, detail)
			_, _ = fmt.Fprintln(renderer.out)
		}
	}

	if !yes {
		if jsonOut {
			return errConfirmationRequired
		}
		_, _ = fmt.Fprintf(renderer.out, "%s ", renderer.renderPrompt(fmt.Sprintf("Delete deployment %q and all its resources? [y/N]:", key)))
		var confirm string
		if _, err := fmt.Scanln(&confirm); err != nil || (confirm != "y" && confirm != "Y") {
			_, _ = fmt.Fprintln(renderer.out, renderer.renderMuted("Cancelled."))
			return nil
		}
	}

	var (
		resp *types.DeleteDeploymentResponse
		err  error
	)
	if rollback {
		resp, err = client.RollbackDeployment(ctx, key, force, orphan, parallelism)
	} else {
		resp, err = client.DeleteDeployment(ctx, key, force, orphan, parallelism)
	}
	if err != nil {
		return err
	}

	if !wait {
		if jsonOut {
			return printJSON(resp)
		}
		renderer.writeLabelValue("Deployment", 11, resp.DeploymentKey)
		renderer.writeLabelStyledValue("Status", 11, renderer.renderStatus(string(resp.Status)))
		message := "Deletion in progress. Use 'praxis get Deployment/" + key + "' to check progress."
		if rollback {
			message = "Rollback in progress. Use 'praxis get Deployment/" + key + "' to check progress."
		}
		_, _ = fmt.Fprintln(renderer.out, "\n"+renderer.renderMuted(message))
		return nil
	}

	if !jsonOut {
		renderer.writeLabelValue("Deployment", 11, resp.DeploymentKey)
		renderer.writeLabelStyledValue("Status", 11, renderer.renderStatus(string(resp.Status)))
	}

	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}

	err = pollDeployment(ctx, client, key, 2*time.Second, flags.outputFormat(), renderer, types.DeploymentDeleted)
	if cancel != nil {
		cancel()
	}
	if isTimeoutError(err) {
		printTimeoutError(renderer, timeout, key)
		os.Exit(2)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("interrupted while waiting for deployment %q; deletion continues in the background — use 'praxis get Deployment/%s' to check progress", key, key)
	}
	return err
}

// deleteWorkspace removes a workspace from the configuration.
func deleteWorkspace(ctx context.Context, flags *rootFlags, name string) error {
	renderer := flags.renderer()
	client := flags.newClient()

	if err := client.DeleteWorkspace(ctx, name); err != nil {
		return err
	}

	cliCfg := LoadCLIConfig()
	if cliCfg.ActiveWorkspace == name {
		cliCfg.ActiveWorkspace = ""
		if err := SaveCLIConfig(cliCfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
	}

	if flags.outputFormat() == OutputJSON {
		return printJSON(map[string]string{"deleted": name})
	}

	renderer.successLine(fmt.Sprintf("Workspace %q deleted.", name))
	return nil
}

// deleteTemplate removes a template from the registry.
func deleteTemplate(ctx context.Context, flags *rootFlags, name string) error {
	renderer := flags.renderer()
	client := flags.newClient()

	if err := client.DeleteTemplate(ctx, name); err != nil {
		return err
	}

	if flags.outputFormat() == OutputJSON {
		return printJSON(map[string]string{"deleted": name})
	}

	renderer.successLine(fmt.Sprintf("Deleted template %q", name))
	return nil
}

// deleteSink removes a notification sink.
func deleteSink(ctx context.Context, flags *rootFlags, name string) error {
	if err := flags.newClient().RemoveNotificationSink(ctx, name); err != nil {
		return err
	}
	if flags.outputFormat() == OutputJSON {
		return printJSON(map[string]string{"removed": name})
	}
	flags.renderer().successLine(fmt.Sprintf("Notification sink %q removed.", name))
	return nil
}

// deleteResource deletes an individual standalone import through Core's
// ownership-serialized command path.
func deleteResource(ctx context.Context, flags *rootFlags, kind, key string, yes bool) error {
	renderer := flags.renderer()
	client := flags.newClient()
	resolvedKey, err := flags.resolveScopedResourceKey(ctx, client, kind, key)
	if err != nil {
		return err
	}

	if !yes {
		if flags.outputFormat() == OutputJSON {
			return errConfirmationRequired
		}
		_, _ = fmt.Fprintf(renderer.out, "%s ", renderer.renderPrompt(fmt.Sprintf("Delete %s/%s? This cannot be undone. [y/N]:", kind, resolvedKey)))
		var confirm string
		if _, err := fmt.Scanln(&confirm); err != nil || (confirm != "y" && confirm != "Y") {
			_, _ = fmt.Fprintln(renderer.out, renderer.renderMuted("Cancelled."))
			return nil
		}
	}

	if err := client.DeleteResource(ctx, kind, resolvedKey); err != nil {
		return err
	}

	if flags.outputFormat() == OutputJSON {
		return printJSON(map[string]string{"deleted": kind + "/" + resolvedKey})
	}

	renderer.successLine(fmt.Sprintf("Deleted %s/%s", kind, resolvedKey))
	return nil
}
