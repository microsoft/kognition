// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kognition-ai/kognition/internal/installretire"
)

var (
	retireControlNamespace string
	retireKeySecret        string
	retireExecute          bool
	retireConfirm          string
	retireAuditFile        string
	retireSettle           time.Duration
)

var retireRuntimeApprovalsCmd = &cobra.Command{
	Use:   "retire-runtime-approvals",
	Short: "Uninstall step: destroy the runtime binding keys, then release the approval retention records",
	Long: `Retire an installation's RuntimeApproval retention records so that it can be uninstalled cleanly.

After any Tool call the controller keeps a RuntimeApprovalTombstone, and its quota ticket, for 90 days:
the tombstone answers a replayed invocation, and it can do that only while the runtime binding key that
signed it is retained. Once the controller is uninstalled nothing releases them, and the namespace and
the CRDs stay Terminating until the deadline.

This command is for an installation whose keys are being destroyed. It never releases a record while the
keys exist. In order, it:

  1. refuses while any workload, in any namespace, still reads the keys (the keys are read at start,
     so a running workload keeps them in memory; unfinished Jobs and standalone ReplicaSets can start
     one later), including through envFrom in the control namespace; while a key ring sits in a Secret
     other than the one named, in another namespace, or the key-state Lease in another namespace (a
     wrong --key-secret or --control-namespace); while the Secret is owned by Helm, another object, or
     a GitOps or secret-operator source that would recreate it; or when you lack a permission it needs;
  2. writes a record of its intent, and stops if it cannot (see --audit-file);
  3. deletes the key Secret and the key-state Lease, each only if it is still the object it inspected;
  4. checks that neither comes back and that no workload started using the keys, and stops if so;
  5. releases only the retention finalizers of tombstones and quota tickets (a ticket's legacy
     finalizer included).

It leaves live RuntimeApprovals alone: their decision evidence may not be delivered yet. It does not
uninstall Helm releases, remove CRDs, or delete namespaces. Run it after "helm uninstall", then delete
the namespaces and CRDs.

Without --execute it only prints the plan and what blocks it. A reinstall that must keep the keys (for
example a GitOps installation that preprovisions them) must not use this command: the fence it releases
is what protects that reinstall from a replayed invocation.`,
	Example: `  # What would happen, and what blocks it
  kognitionctl retire-runtime-approvals

  # Do it, against the cluster named by your current kube context
  kognitionctl retire-runtime-approvals --execute --confirm kind-kognition`,
	Args:              cobra.NoArgs,
	SilenceUsage:      true,
	PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	RunE:              runRetireRuntimeApprovals,
}

func init() {
	flags := retireRuntimeApprovalsCmd.Flags()
	flags.StringVar(&retireControlNamespace, "control-namespace", installretire.DefaultControlNamespace, "Namespace of the controller, the gateways and the key Secret")
	flags.StringVar(&retireKeySecret, "key-secret", installretire.DefaultKeySecret, "Secret that holds the runtime binding keys (runtimeAuth.existingSecret, or <release>-runtime-auth)")
	flags.BoolVar(&retireExecute, "execute", false, "Change the cluster. Without it only the plan is printed")
	flags.StringVar(&retireConfirm, "confirm", "", "The kube context this runs against; required with --execute")
	flags.StringVar(&retireAuditFile, "audit-file", "", "File for the record of intent and outcome (default: kognition-runtime-approvals-retirement-<time>.json here)")
	flags.DurationVar(&retireSettle, "settle", 5*time.Second, "How long to wait before checking that the destroyed keys stay destroyed")
	rootCmd.AddCommand(retireRuntimeApprovalsCmd)
}

// retireCluster says which cluster the command is about to change. A variable so a test can name one.
var retireCluster = currentKubeCluster

func currentKubeCluster() (installretire.Cluster, error) {
	overrides := &clientcmd.ConfigOverrides{}
	if kubeContext != "" {
		overrides.CurrentContext = kubeContext
	}
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(&clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfigPath()}, overrides)
	raw, err := loader.RawConfig()
	if err != nil {
		return installretire.Cluster{}, fmt.Errorf("read kubeconfig: %w", err)
	}
	name := raw.CurrentContext
	if kubeContext != "" {
		name = kubeContext
	}
	cluster := installretire.Cluster{Context: name}
	if config, err := loader.ClientConfig(); err == nil {
		cluster.Server = config.Host
	}
	return cluster, nil
}

func runRetireRuntimeApprovals(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if k8sCoreClient == nil || k8sDynClient == nil {
		if err := initK8sClient(); err != nil {
			return fmt.Errorf("connect to the cluster: %w", err)
		}
	}
	cluster, err := retireCluster()
	if err != nil {
		return err
	}
	retirer := &installretire.Retirer{Core: k8sCoreClient, Dynamic: k8sDynClient, Cluster: cluster}
	auditPath := ""
	if retireExecute {
		auditPath = retireAuditFile
		if auditPath == "" {
			auditPath = "kognition-runtime-approvals-retirement-" + time.Now().UTC().Format("20060102T150405Z") + ".json"
		}
		retirer.Audit = installretire.FileAudit{Path: auditPath}
	}
	report, runErr := retirer.Run(ctx, installretire.Options{
		ControlNamespace: retireControlNamespace, KeySecret: retireKeySecret,
		Execute: retireExecute, Confirm: retireConfirm, Settle: retireSettle,
	})
	if errors.Is(runErr, installretire.ErrNotConfirmed) {
		// Nothing was inspected, so there is no report to print.
		return runErr
	}
	if report != nil {
		if outputFormat == "json" {
			encoded, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
		} else {
			printRetireReport(cmd.OutOrStdout(), report, runErr)
		}
		if (report.Phase == installretire.PhaseCompleted || report.Phase == installretire.PhaseFailed) && auditPath != "" {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Record of this retirement: %s\n", auditPath)
		}
		if errors.Is(runErr, installretire.ErrBlocked) && outputFormat != "json" {
			// The report above lists the blockers; do not say them again in the error.
			return fmt.Errorf("%w: %d thing(s) to fix first, listed above", installretire.ErrBlocked, len(report.Blockers))
		}
	}
	return runErr
}

func printRetireReport(w io.Writer, report *installretire.Report, runErr error) {
	mode := "plan: nothing was changed"
	switch {
	case report.Executed && report.Phase == installretire.PhaseCompleted:
		mode = "executed"
	case report.Executed && report.Phase == installretire.PhaseFailed:
		mode = "executed, and failed part way"
	case report.Executed:
		mode = "executed"
	}
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format+"\n", args...) }
	p("Cluster:           %s %s", report.Cluster.Context, report.Cluster.Server)
	p("Control namespace: %s", report.ControlNamespace)
	p("Acting as:         %s", report.Actor)
	p("Mode:              %s", mode)
	p("")
	p("Runtime binding keys")
	p("  Secret %s: %s", report.KeySecret.Name, report.KeySecret.Action)
	p("  Lease  %s: %s", report.BindingKeysLease.Name, report.BindingKeysLease.Action)
	p("Retention records")
	p("  RuntimeApprovalTombstones:   %d found, %d released, %d already released", report.Tombstones.Found, len(report.Tombstones.Released), report.Tombstones.AlreadyReleased)
	p("  RuntimeApprovalQuotaTickets: %d found, %d released, %d already released", report.QuotaTickets.Found, len(report.QuotaTickets.Released), report.QuotaTickets.AlreadyReleased)
	p("  Live RuntimeApprovals left in place: %d (their decision evidence may not be delivered)", report.ApprovalsHeld)
	if report.ApprovalsHeld > 0 {
		p("  They keep their namespace and the runtimeapprovals CRD Terminating: releasing them is an owner decision.")
	}
	for _, failure := range append(append([]string{}, report.Tombstones.Failed...), report.QuotaTickets.Failed...) {
		p("  FAILED: %s", failure)
	}
	for _, blocker := range report.Blockers {
		p("BLOCKED: %s", blocker)
	}
	for _, warning := range report.Warnings {
		p("WARNING: %s", warning)
	}
	if runErr != nil && len(report.Blockers) == 0 {
		p("ERROR: %v", runErr)
	}
	if !report.Executed && len(report.Blockers) == 0 && !errors.Is(runErr, installretire.ErrBlocked) {
		p("")
		p("To do this, run it again with: --execute --confirm %s%s", report.Cluster.Context, retireFlagsHint())
		p("It destroys the runtime binding keys. Do not use it if this installation will be reinstalled with the same keys.")
	}
}

// retireFlagsHint repeats the flags that are not the defaults, so the printed command is the one to run.
func retireFlagsHint() string {
	var hint strings.Builder
	if retireControlNamespace != installretire.DefaultControlNamespace {
		hint.WriteString(" --control-namespace " + retireControlNamespace)
	}
	if retireKeySecret != installretire.DefaultKeySecret {
		hint.WriteString(" --key-secret " + retireKeySecret)
	}
	return hint.String()
}
