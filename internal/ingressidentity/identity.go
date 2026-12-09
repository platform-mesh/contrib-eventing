/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

// Package ingressidentity gives the ingress its own kcp identity. The ingress
// only reads EventPublishers through the providers export, and it is the one
// component reachable from outside the cluster, so it must not hold the admin
// kubeconfig of eventing's workspace. The subscription controller, which does,
// keeps a ServiceAccount in that workspace that may only read the export, and
// writes a short-lived token for it into a Secret the ingress mounts.
//
// The Secret has the layout of the platform-mesh-operator's connection
// Secrets: kubeconfig, whose user reads the token from the file next to it,
// and token. client-go re-reads the file, so a renewed token takes effect
// without a restart.
package ingressidentity

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.platform-mesh.io/golang-commons/logger"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// Name is the ServiceAccount, ClusterRole and ClusterRoleBinding in
	// eventing's workspace.
	Name = "contrib-eventing-ingress"
	// Namespace holds the ServiceAccount in eventing's workspace.
	Namespace = "default"

	// KubeconfigKey and TokenKey are the keys of the Secret.
	KubeconfigKey = "kubeconfig"
	TokenKey      = "token"

	// ExpiresAnnotation is when the token in the Secret expires, RFC 3339.
	ExpiresAnnotation = "eventing.platform-mesh.io/token-expires"
	// ServiceAccountAnnotation is the UID of the ServiceAccount the token is
	// for. A ServiceAccount made anew invalidates its old tokens.
	ServiceAccountAnnotation = "eventing.platform-mesh.io/service-account-uid"
)

// Identity keeps the ingress' ServiceAccount, its rights and its token.
type Identity struct {
	// KCP is admin in eventing's workspace, KCPConfig its config. The
	// kubeconfig the ingress gets points at the same workspace.
	KCP       ctrlruntimeclient.Client
	KCPConfig *rest.Config
	// Local writes the Secret in the runtime cluster.
	Local ctrlruntimeclient.Client
	// SecretNamespace and SecretName are the Secret the ingress mounts.
	SecretNamespace, SecretName string
	// Owner, if set, owns the Secret, so it goes when eventing does.
	Owner *metav1.OwnerReference
	// Export is the providers export, EndpointSlice its APIExportEndpointSlice.
	Export, EndpointSlice string
	// Lifetime is how long a token is valid. It is renewed at half of it.
	Lifetime time.Duration
	Log      *logger.Logger
	// Now is time.Now, for tests.
	Now func() time.Time
}

// Rules are all the ingress may do in eventing's workspace: find the virtual
// workspace of the providers export, and read through it. Nothing else, not
// even read anything else in the workspace.
func (i *Identity) Rules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{
			APIGroups:     []string{"apis.kcp.io"},
			Resources:     []string{"apiexportendpointslices"},
			ResourceNames: []string{i.EndpointSlice},
			Verbs:         []string{"get"},
		},
		{
			// The apiexport provider watches the slice; list and watch can't
			// be limited by name without a field selector.
			APIGroups: []string{"apis.kcp.io"},
			Resources: []string{"apiexportendpointslices"},
			Verbs:     []string{"list", "watch"},
		},
		{
			APIGroups:     []string{"apis.kcp.io"},
			Resources:     []string{"apiexports/content"},
			ResourceNames: []string{i.Export},
			Verbs:         []string{"get", "list", "watch"},
		},
	}
}

// Run reconciles until ctx is done: at once, then when the token is due, at
// least every interval.
func (i *Identity) Run(ctx context.Context, interval time.Duration) error { // coverage-ignore
	for {
		next, err := i.Reconcile(ctx)
		if err != nil {
			i.Log.Error().Err(err).Msg("unable to keep the ingress' kcp identity")
			next = 30 * time.Second
		}
		next = min(next, interval)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(next):
		}
	}
}

// Reconcile makes sure the ServiceAccount, its rights and a token that is
// not due are there. It returns when the token is due.
func (i *Identity) Reconcile(ctx context.Context) (time.Duration, error) {
	sa, err := i.ensureRBAC(ctx)
	if err != nil {
		return 0, err
	}
	kubeconfig, err := i.kubeconfig()
	if err != nil {
		return 0, err
	}

	secret := &corev1.Secret{}
	err = i.Local.Get(ctx, ctrlruntimeclient.ObjectKey{Namespace: i.SecretNamespace, Name: i.SecretName}, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, fmt.Errorf("get Secret %s/%s: %w", i.SecretNamespace, i.SecretName, err)
	}
	if err == nil {
		if due, ok := i.due(secret, sa, kubeconfig); ok {
			return due, nil
		}
	}

	token, expires, err := i.requestToken(ctx, sa)
	if err != nil {
		return 0, err
	}
	secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: i.SecretNamespace, Name: i.SecretName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.Local, secret, func() error {
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[ExpiresAnnotation] = expires.UTC().Format(time.RFC3339)
		secret.Annotations[ServiceAccountAnnotation] = string(sa.UID)
		if i.Owner != nil {
			secret.OwnerReferences = []metav1.OwnerReference{*i.Owner}
		}
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{KubeconfigKey: kubeconfig, TokenKey: []byte(token)}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("write Secret %s/%s: %w", i.SecretNamespace, i.SecretName, err)
	}
	i.Log.Info().Str("secret", i.SecretNamespace+"/"+i.SecretName).Time("expires", expires).Msg("renewed the ingress' kcp token")
	return i.renewAt(expires).Sub(i.now()), nil
}

// due reports when the token in the Secret needs renewing, and false if it
// already does.
func (i *Identity) due(secret *corev1.Secret, sa *corev1.ServiceAccount, kubeconfig []byte) (time.Duration, bool) {
	if secret.Annotations[ServiceAccountAnnotation] != string(sa.UID) ||
		string(secret.Data[KubeconfigKey]) != string(kubeconfig) || len(secret.Data[TokenKey]) == 0 {
		return 0, false
	}
	expires, err := time.Parse(time.RFC3339, secret.Annotations[ExpiresAnnotation])
	if err != nil {
		return 0, false
	}
	// A token that outlives the lifetime was made before it was shortened.
	if expires.After(i.now().Add(i.Lifetime)) {
		return 0, false
	}
	left := i.renewAt(expires).Sub(i.now())
	return left, left > 0
}

// renewAt is half way through the token's life, as the Secret says it.
func (i *Identity) renewAt(expires time.Time) time.Time {
	return expires.Add(-i.Lifetime / 2)
}

func (i *Identity) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

func (i *Identity) ensureRBAC(ctx context.Context) (*corev1.ServiceAccount, error) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: Namespace}}
	if err := i.KCP.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("create namespace %s: %w", Namespace, err)
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: Name}}
	if err := i.KCP.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("create ServiceAccount %s: %w", Name, err)
	}
	if err := i.KCP.Get(ctx, ctrlruntimeclient.ObjectKeyFromObject(sa), sa); err != nil {
		return nil, fmt.Errorf("get ServiceAccount %s: %w", Name, err)
	}

	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: Name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.KCP, role, func() error {
		role.Rules = i.Rules()
		return nil
	}); err != nil {
		return nil, fmt.Errorf("write ClusterRole %s: %w", Name, err)
	}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: Name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, i.KCP, binding, func() error {
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: Name}
		binding.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: Namespace, Name: Name}}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("write ClusterRoleBinding %s: %w", Name, err)
	}
	return sa, nil
}

func (i *Identity) requestToken(ctx context.Context, sa *corev1.ServiceAccount) (string, time.Time, error) {
	tr := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: ptr.To(int64(i.Lifetime / time.Second))},
	}
	if err := i.KCP.SubResource("token").Create(ctx, sa, tr); err != nil {
		return "", time.Time{}, fmt.Errorf("request a token for ServiceAccount %s: %w", Name, err)
	}
	if tr.Status.Token == "" {
		return "", time.Time{}, fmt.Errorf("kcp returned no token for ServiceAccount %s", Name)
	}
	return tr.Status.Token, tr.Status.ExpirationTimestamp.Time, nil
}

// kubeconfig points at eventing's workspace, like KCPConfig, and reads the
// token from the file next to it.
func (i *Identity) kubeconfig() ([]byte, error) {
	ca := i.KCPConfig.CAData
	if len(ca) == 0 && i.KCPConfig.CAFile != "" {
		var err error
		if ca, err = os.ReadFile(i.KCPConfig.CAFile); err != nil {
			return nil, fmt.Errorf("read the kcp CA: %w", err)
		}
	}
	cfg := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{"kcp": {
			Server:                   i.KCPConfig.Host,
			CertificateAuthorityData: ca,
			TLSServerName:            i.KCPConfig.ServerName,
			InsecureSkipTLSVerify:    i.KCPConfig.Insecure,
		}},
		// Relative to the kubeconfig, so the Secret mounts anywhere.
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{Name: {TokenFile: TokenKey}},
		Contexts:       map[string]*clientcmdapi.Context{"kcp": {Cluster: "kcp", AuthInfo: Name}},
		CurrentContext: "kcp",
	}
	return clientcmd.Write(cfg)
}
