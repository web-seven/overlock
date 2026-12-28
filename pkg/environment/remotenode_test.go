package environment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/web-seven/overlock/api/v1alpha1"
	"github.com/web-seven/overlock/internal/namespace"
)

func remoteNodeScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := errors.Join(corev1.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func TestApplyRemoteNodeStoresKeyFirst(t *testing.T) {
	ctx := context.Background()
	var applied []string
	c := fake.NewClientBuilder().WithScheme(remoteNodeScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		// The fake client does not create objects with server-side apply.
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
			applied = append(applied, obj.GetObjectKind().GroupVersionKind().Kind)
			if err := c.Create(ctx, obj); !apierrors.IsAlreadyExists(err) {
				return err
			}
			return c.Update(ctx, obj)
		},
	}).Build()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := NodeSpec{Name: "worker", Host: "10.0.0.5", User: "root", Port: 22, Key: key}
	if err := applyRemoteNode(ctx, c, spec, zap.NewNop().Sugar()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(applied, ","); got != "Secret,RemoteNode,Secret" {
		t.Errorf("applied %s", got)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace.Namespace, Name: "worker-ssh"}, secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[v1alpha1.DefaultSSHSecretKey]) != "private" || len(secret.OwnerReferences) != 1 {
		t.Errorf("secret = %+v", secret)
	}
}

// The reason of the operator must survive API errors at the end of the wait.
func TestWaitRemoteNodeReportsReason(t *testing.T) {
	rn := &v1alpha1.RemoteNode{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	rn.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "Unreachable", Message: "no route"}}
	calls := 0
	c := fake.NewClientBuilder().WithScheme(remoteNodeScheme(t)).WithObjects(rn).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if calls++; calls > 1 {
				return errors.New("rate limiter")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	err := waitRemoteNode(context.Background(), c, "worker", remoteNodePollInterval+500*time.Millisecond, zap.NewNop().Sugar())
	if err == nil || !strings.Contains(err.Error(), "Unreachable: no route") {
		t.Errorf("waitRemoteNode() = %v", err)
	}
}

func TestRemoteNodeManifest(t *testing.T) {
	out, err := RemoteNodeManifest(NodeSpec{Name: "worker", Host: "10.0.0.5", User: "root", Port: 22, Key: "~/.ssh/id_rsa", Scopes: []string{"engine"}, Taints: []string{"dedicated:gpu"}, Cpu: "2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kind: RemoteNode", "host: 10.0.0.5", "overlock.app/scope: engine", `node-role.kubernetes.io/engine: ""`, "dedicated: gpu", "effect: NoSchedule", "name: worker-ssh"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("manifest lacks %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"status", "creationTimestamp", "id_rsa"} {
		if strings.Contains(string(out), unwanted) {
			t.Errorf("manifest contains %q:\n%s", unwanted, out)
		}
	}
}

func TestRemoteNodeRequiresConnection(t *testing.T) {
	valid := NodeSpec{Name: "worker", Host: "10.0.0.5", User: "root", Port: 22}
	for name, mutate := range map[string]func(*NodeSpec){
		"name":  func(s *NodeSpec) { s.Name = "" },
		"host":  func(s *NodeSpec) { s.Host = "" },
		"user":  func(s *NodeSpec) { s.User = "" },
		"port":  func(s *NodeSpec) { s.Port = 0 },
		"mount": func(s *NodeSpec) { s.Mount = []string{"/a:/b"} },
	} {
		spec := valid
		mutate(&spec)
		if _, err := remoteNode(spec); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := readSSHKey(""); err == nil {
		t.Error("expected error without an SSH key")
	}
}
