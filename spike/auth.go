package main

// Kubelet-API auth without k8s.io/apiserver.
//
// VK's nodeutil.WebhookAuth does this through the apiserver's delegating
// authenticator/authorizer, which pulls ~190 packages into the binary. The
// logic a kubelet actually applies is small:
//
//   - authn: a client cert verified against the client CA (CN = user,
//     O = groups), else a bearer token checked with a TokenReview;
//   - authz: a SubjectAccessReview on nodes/<subresource> for this node, with
//     the subresource taken from the path the way the kubelet does.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type kubeletAuth struct {
	client   kubernetes.Interface
	nodeName string

	mu    sync.Mutex
	cache map[string]time.Time // allowed decisions, keyed by user+attrs
}

func newKubeletAuth(client kubernetes.Interface, nodeName string) *kubeletAuth {
	return &kubeletAuth{client: client, nodeName: nodeName, cache: map[string]time.Time{}}
}

func (a *kubeletAuth) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, groups, uid, ok := a.authenticate(r)
		if !ok {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if !a.authorize(r.Context(), user, groups, uid, verbFor(r.Method), subresourceFor(r.URL.Path)) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *kubeletAuth) authenticate(r *http.Request) (user string, groups []string, uid string, ok bool) {
	// The TLS listener verified any client cert against the client CA
	// (VerifyClientCertIfGiven), so a peer cert here is a trusted one.
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 {
		leaf := r.TLS.VerifiedChains[0][0]
		return leaf.Subject.CommonName, leaf.Subject.Organization, "", leaf.Subject.CommonName != ""
	}
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || token == "" {
		return "", nil, "", false
	}
	tr, err := a.client.AuthenticationV1().TokenReviews().Create(r.Context(),
		&authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: token}}, metav1.CreateOptions{})
	if err != nil || !tr.Status.Authenticated {
		return "", nil, "", false
	}
	return tr.Status.User.Username, tr.Status.User.Groups, tr.Status.User.UID, true
}

func (a *kubeletAuth) authorize(ctx context.Context, user string, groups []string, uid, verb, sub string) bool {
	key := user + "|" + strings.Join(groups, ",") + "|" + verb + "|" + sub
	a.mu.Lock()
	if exp, ok := a.cache[key]; ok && time.Now().Before(exp) {
		a.mu.Unlock()
		return true
	}
	a.mu.Unlock()

	sar, err := a.client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authzv1.SubjectAccessReview{
		Spec: authzv1.SubjectAccessReviewSpec{
			User: user, Groups: groups, UID: uid,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Verb: verb, Resource: "nodes", Subresource: sub, Name: a.nodeName,
			},
		},
	}, metav1.CreateOptions{})
	if err != nil || !sar.Status.Allowed {
		return false // denials are not cached: cheap to retry, quick to fix
	}
	a.mu.Lock()
	a.cache[key] = time.Now().Add(5 * time.Minute)
	a.mu.Unlock()
	return true
}

// As the kubelet maps them (pkg/kubelet/server/auth.go).
func subresourceFor(path string) string {
	switch {
	case path == "/stats" || strings.HasPrefix(path, "/stats/"):
		return "stats"
	case path == "/metrics" || strings.HasPrefix(path, "/metrics/"):
		return "metrics"
	case path == "/logs" || strings.HasPrefix(path, "/logs/"):
		return "log"
	default: // /containerLogs, /pods, /exec, ... are all nodes/proxy
		return "proxy"
	}
}

func verbFor(method string) string {
	switch method {
	case http.MethodPost:
		return "create"
	case http.MethodPut:
		return "update"
	case http.MethodPatch:
		return "patch"
	case http.MethodDelete:
		return "delete"
	default:
		return "get"
	}
}
