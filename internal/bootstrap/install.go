package bootstrap

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/web-seven/overlock/internal/namespace"
)

const (
	// FieldOwner is the server-side apply field manager of the CLI.
	FieldOwner = "overlock"

	crdTimeout   = time.Minute
	pollInterval = 2 * time.Second
)

// InstallOperator installs or upgrades the operator with server-side apply and
// waits until its CRDs are established.
func InstallOperator(ctx context.Context, c client.Client, opts Options, logger *zap.SugaredLogger) error {
	objs, err := Manifests(opts)
	if err != nil {
		return err
	}
	logger.Debugf("Installing Overlock operator %s", opts.Image)
	for _, obj := range objs {
		if err := c.Patch(ctx, obj, client.Apply, client.FieldOwner(FieldOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("failed to apply %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}
	for _, name := range []string{"environments.overlock.app", "remotenodes.overlock.app"} {
		if err := waitCRDEstablished(ctx, c, name); err != nil {
			return err
		}
	}
	return nil
}

func waitCRDEstablished(ctx context.Context, c client.Client, name string) error {
	err := wait.PollUntilContextTimeout(ctx, pollInterval, crdTimeout, true, func(ctx context.Context) (bool, error) {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := c.Get(ctx, types.NamespacedName{Name: name}, crd); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		for _, cond := range crd.Status.Conditions {
			if cond.Type == apiextensionsv1.Established && cond.Status == apiextensionsv1.ConditionTrue {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("CRD %s is not established: %w", name, err)
	}
	return nil
}

// imagePullHint tells how to check why the operator does not start.
func imagePullHint() string {
	return "check the operator image with: kubectl -n " + namespace.Namespace + " describe pods"
}
