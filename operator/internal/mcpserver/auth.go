package mcpserver

import (
	"context"
	"errors"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
)

var (
	ErrUnauthenticated = errors.New("bearer token rejected")
	ErrUnavailable     = errors.New("token review unavailable")
)

// Authenticate reviews the bearer token of an Authorization header for audience.
func Authenticate(ctx context.Context, reviews authenticationclient.AuthenticationV1Interface, header, audience string) (*authnv1.UserInfo, error) {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || token == "" || reviews == nil {
		return nil, ErrUnauthenticated
	}
	review, err := reviews.TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token, Audiences: []string{audience}}}, metav1.CreateOptions{})
	if err != nil {
		return nil, ErrUnavailable
	}
	if !review.Status.Authenticated || review.Status.Error != "" {
		return nil, ErrUnauthenticated
	}
	return &review.Status.User, nil
}

// ServiceAccount splits a ServiceAccount username into namespace and name.
func ServiceAccount(user *authnv1.UserInfo) (namespace, name string, ok bool) {
	parts := strings.Split(user.Username, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" || parts[3] == "" {
		return "", "", false
	}
	return parts[2], parts[3], true
}

// Allowed checks a SubjectAccessReview for an authenticated user.
func Allowed(ctx context.Context, reviews authorizationclient.AuthorizationV1Interface, user *authnv1.UserInfo, attributes authzv1.ResourceAttributes) (bool, error) {
	extra := make(map[string]authzv1.ExtraValue, len(user.Extra))
	for key, value := range user.Extra {
		extra[key] = authzv1.ExtraValue(value)
	}
	review, err := reviews.SubjectAccessReviews().Create(ctx, &authzv1.SubjectAccessReview{Spec: authzv1.SubjectAccessReviewSpec{
		User: user.Username, UID: user.UID, Groups: user.Groups, Extra: extra, ResourceAttributes: &attributes}}, metav1.CreateOptions{})
	if err != nil || review.Status.EvaluationError != "" {
		return false, ErrUnavailable
	}
	return review.Status.Allowed && !review.Status.Denied, nil
}
