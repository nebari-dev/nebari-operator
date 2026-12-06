/*
Copyright 2026, OpenTeams.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	egv1alpha1 "github.com/envoyproxy/gateway/api/v1alpha1"
	appsv1 "github.com/nebari-dev/nebari-operator/api/v1"
	"github.com/nebari-dev/nebari-operator/internal/config"
	"github.com/nebari-dev/nebari-operator/internal/controller/reconcilers/auth/providers"
	"github.com/nebari-dev/nebari-operator/internal/controller/utils/conditions"
	"github.com/nebari-dev/nebari-operator/internal/controller/utils/constants"
	"github.com/nebari-dev/nebari-operator/internal/controller/utils/naming"
	"github.com/nebari-dev/nebari-operator/internal/controller/utils/ptr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// verifyEndpointOverrides checks that the SecurityPolicy's endpoint overrides match expectations.
func verifyEndpointOverrides(t *testing.T, sp *egv1alpha1.SecurityPolicy, expected providers.OIDCEndpointOverrides) {
	t.Helper()
	p := sp.Spec.OIDC.Provider
	verifyOptionalEndpoint(t, "token", p.TokenEndpoint, expected.Token)
	verifyOptionalEndpoint(t, "authorization", p.AuthorizationEndpoint, expected.Authorization)
	verifyOptionalEndpoint(t, "endSession", p.EndSessionEndpoint, expected.EndSession)
}

func verifyOptionalEndpoint(t *testing.T, name string, actual, expected *string) {
	t.Helper()
	if expected != nil {
		if actual == nil || *actual != *expected {
			t.Errorf("expected %s endpoint %q, got %v", name, *expected, actual)
		}
	} else if actual != nil {
		t.Errorf("expected no explicit %s endpoint, got %q", name, *actual)
	}
}

// mockProvider implements OIDCProvider for testing
type mockProvider struct {
	issuerURL              string
	endpointOverrides      providers.OIDCEndpointOverrides
	endpointOverridesError error
	clientID               string
	supportsProvisioning   bool
	provisionError         error
	deleteError            error
	issuerError            error
	provisionCount         int // tracks how many times ProvisionClient was called
	jwksURL                string
	jwksError              error
	configureTECount       int // tracks ConfigureTokenExchange calls
	cleanupTECount         int // tracks CleanupTokenExchange calls
	cleanupTEError         error
}

func (m *mockProvider) GetJWKSURL(_ context.Context, _ *appsv1.NebariApp) (string, error) {
	if m.jwksError != nil {
		return "", m.jwksError
	}
	return m.jwksURL, nil
}

func (m *mockProvider) GetIssuerURL(ctx context.Context, nebariApp *appsv1.NebariApp) (string, error) {
	if m.issuerError != nil {
		return "", m.issuerError
	}
	return m.issuerURL, nil
}

func (m *mockProvider) GetEndpointOverrides(_ context.Context, _ *appsv1.NebariApp) (providers.OIDCEndpointOverrides, error) {
	return m.endpointOverrides, m.endpointOverridesError
}

func (m *mockProvider) GetExternalIssuerURL(ctx context.Context, nebariApp *appsv1.NebariApp) (string, error) {
	if m.issuerError != nil {
		return "", m.issuerError
	}
	return m.issuerURL, nil
}

func (m *mockProvider) GetClientID(ctx context.Context, nebariApp *appsv1.NebariApp) string {
	return m.clientID
}

func (m *mockProvider) ProvisionClient(ctx context.Context, nebariApp *appsv1.NebariApp) error {
	m.provisionCount++
	return m.provisionError
}

func (m *mockProvider) DeleteClient(ctx context.Context, nebariApp *appsv1.NebariApp) error {
	return m.deleteError
}

func (m *mockProvider) SupportsProvisioning() bool {
	return m.supportsProvisioning
}

func (m *mockProvider) ConfigureTokenExchange(ctx context.Context, nebariApp *appsv1.NebariApp, peerClientIDs []string) error {
	m.configureTECount++
	return nil
}

func (m *mockProvider) CleanupTokenExchange(ctx context.Context, nebariApp *appsv1.NebariApp) error {
	m.cleanupTECount++
	return m.cleanupTEError
}

func TestGetProvider(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)

	keycloakProvider := &mockProvider{
		issuerURL: "https://keycloak.example.com/realms/test",
		clientID:  "test-client",
	}
	genericProvider := &mockProvider{
		issuerURL: "https://accounts.google.com",
		clientID:  "generic-client",
	}

	reconciler := &AuthReconciler{
		Scheme: scheme,
		Providers: map[string]providers.OIDCProvider{
			constants.ProviderKeycloak:    keycloakProvider,
			constants.ProviderGenericOIDC: genericProvider,
		},
	}

	tests := []struct {
		name             string
		nebariApp        *appsv1.NebariApp
		expectError      bool
		expectedProvider providers.OIDCProvider
	}{
		{
			name: "Keycloak provider specified",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
					},
				},
			},
			expectError:      false,
			expectedProvider: keycloakProvider,
		},
		{
			name: "Generic OIDC provider specified",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderGenericOIDC,
					},
				},
			},
			expectError:      false,
			expectedProvider: genericProvider,
		},
		{
			name: "Default provider (empty string)",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: "",
					},
				},
			},
			expectError:      false,
			expectedProvider: keycloakProvider,
		},
		{
			name: "Unsupported provider",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: "unsupported-provider",
					},
				},
			},
			expectError:      true,
			expectedProvider: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := reconciler.getProvider(tt.nebariApp)

			if tt.expectError && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("expected no error, got: %v", err)
			}
			if !tt.expectError && provider != tt.expectedProvider {
				t.Errorf("expected provider %v, got %v", tt.expectedProvider, provider)
			}
		})
	}
}

func TestValidateAuthConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)

	tests := []struct {
		name        string
		nebariApp   *appsv1.NebariApp
		secret      *corev1.Secret
		expectError bool
	}{
		{
			name: "Valid secret exists",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: naming.ClientSecretName(&appsv1.NebariApp{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-app",
							Namespace: "default",
						},
					}),
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			expectError: false,
		},
		{
			name: "Secret not found",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
			},
			secret:      nil,
			expectError: true,
		},
		{
			name: "Secret missing required key",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
			},
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: naming.ClientSecretName(&appsv1.NebariApp{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-app",
							Namespace: "default",
						},
					}),
					Namespace: "default",
				},
				Data: map[string][]byte{
					"wrong-key": []byte("test-secret"),
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.nebariApp)

			if tt.secret != nil {
				builder = builder.WithObjects(tt.secret)
			}

			client := builder.Build()

			reconciler := &AuthReconciler{
				Client:   client,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			err := reconciler.validateAuthConfig(context.Background(), tt.nebariApp)

			if tt.expectError && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("expected no error, got: %v", err)
			}
		})
	}
}

func TestBuildSecurityPolicySpec(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name         string
		nebariApp    *appsv1.NebariApp
		provider     *mockProvider
		expectError  bool
		validateSpec func(*testing.T, egv1alpha1.SecurityPolicySpec)
	}{
		{
			name: "Basic auth config",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
					},
				},
			},
			provider: &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				clientID:  "test-client",
			},
			expectError: false,
			validateSpec: func(t *testing.T, spec egv1alpha1.SecurityPolicySpec) {
				if spec.OIDC == nil {
					t.Error("OIDC config is nil")
					return
				}
				if spec.OIDC.Provider.Issuer != "https://keycloak.example.com/realms/test" {
					t.Errorf("expected issuer https://keycloak.example.com/realms/test, got %s", spec.OIDC.Provider.Issuer)
				}
				if spec.OIDC.ClientID == nil || *spec.OIDC.ClientID != "test-client" {
					t.Errorf("expected clientID test-client, got %v", spec.OIDC.ClientID)
				}
				if *spec.OIDC.RedirectURL != "https://test.example.com/oauth2/callback" {
					t.Errorf("expected redirectURL https://test.example.com/oauth2/callback, got %s", *spec.OIDC.RedirectURL)
				}
				if len(spec.OIDC.Scopes) != 3 {
					t.Errorf("expected 3 default scopes, got %d", len(spec.OIDC.Scopes))
				}
			},
		},
		{
			name: "Custom redirect URI",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:     true,
						Provider:    constants.ProviderKeycloak,
						RedirectURI: "/custom/callback",
					},
				},
			},
			provider: &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				clientID:  "test-client",
			},
			expectError: false,
			validateSpec: func(t *testing.T, spec egv1alpha1.SecurityPolicySpec) {
				if spec.OIDC == nil {
					t.Error("OIDC config is nil")
					return
				}
				if *spec.OIDC.RedirectURL != "https://test.example.com/custom/callback" {
					t.Errorf("expected redirectURL https://test.example.com/custom/callback, got %s", *spec.OIDC.RedirectURL)
				}
			},
		},
		{
			name: "Custom scopes",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
						Scopes:   []string{"openid", "profile", "email", "groups"},
					},
				},
			},
			provider: &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				clientID:  "test-client",
			},
			expectError: false,
			validateSpec: func(t *testing.T, spec egv1alpha1.SecurityPolicySpec) {
				if spec.OIDC == nil {
					t.Error("OIDC config is nil")
					return
				}
				if len(spec.OIDC.Scopes) != 4 {
					t.Errorf("expected 4 custom scopes, got %d", len(spec.OIDC.Scopes))
				}
			},
		},
		{
			name: "DenyRedirect headers",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
						DenyRedirect: []appsv1.DenyRedirectHeader{
							{
								Name:  "X-Requested-With",
								Type:  "Exact",
								Value: "XMLHttpRequest",
							},
						},
					},
				},
			},
			provider: &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				clientID:  "test-client",
			},
			expectError: false,
			validateSpec: func(t *testing.T, spec egv1alpha1.SecurityPolicySpec) {
				if spec.OIDC == nil {
					t.Error("OIDC config is nil")
					return
				}
				if spec.OIDC.DenyRedirect == nil {
					t.Error("DenyRedirect is nil")
					return
				}
				if len(spec.OIDC.DenyRedirect.Headers) != 1 {
					t.Errorf("expected 1 DenyRedirect header, got %d", len(spec.OIDC.DenyRedirect.Headers))
					return
				}
				h := spec.OIDC.DenyRedirect.Headers[0]
				if h.Name != "X-Requested-With" {
					t.Errorf("expected header name X-Requested-With, got %s", h.Name)
				}
				if h.Value != "XMLHttpRequest" {
					t.Errorf("expected header value XMLHttpRequest, got %s", h.Value)
				}
				if h.Type == nil || *h.Type != egv1alpha1.StringMatchExact {
					t.Errorf("expected match type Exact, got %v", h.Type)
				}
			},
		},
		{
			name: "No DenyRedirect when not configured",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
					},
				},
			},
			provider: &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				clientID:  "test-client",
			},
			expectError: false,
			validateSpec: func(t *testing.T, spec egv1alpha1.SecurityPolicySpec) {
				if spec.OIDC == nil {
					t.Error("OIDC config is nil")
					return
				}
				if spec.OIDC.DenyRedirect != nil {
					t.Error("expected DenyRedirect to be nil when not configured")
				}
			},
		},
		{
			name: "Provider returns error",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
					},
				},
			},
			provider: &mockProvider{
				issuerURL:   "",
				clientID:    "test-client",
				issuerError: errors.New("failed to get issuer URL"),
			},
			expectError: true,
		},
		{
			name: "Endpoint overrides error",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
					},
				},
			},
			provider: &mockProvider{
				issuerURL:              "https://keycloak.example.com/realms/test",
				clientID:               "test-client",
				endpointOverridesError: errors.New("failed to resolve endpoints"),
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.nebariApp).
				Build()

			reconciler := &AuthReconciler{
				Client:   client,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			spec, err := reconciler.buildSecurityPolicySpec(context.Background(), tt.nebariApp, tt.provider)

			if tt.expectError && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("expected no error, got: %v", err)
			}

			if !tt.expectError && tt.validateSpec != nil {
				tt.validateSpec(t, spec)
			}
		})
	}
}

// TestBuildSecurityPolicySpec_KeycloakIssuerAndEndpointSplit exercises the
// real KeycloakProvider end-to-end through buildSecurityPolicySpec (issues
// #112, #113 and #186): the token endpoint stays on the in-cluster host
// (Envoy back-channel), and the browser-facing authorization/end-session
// endpoints move to KEYCLOAK_EXTERNAL_URL.
//
// It also locks in the invariant that governs the issuer: it is public
// (https) only when discovery is suppressed. Envoy Gateway performs OIDC
// discovery against the issuer only when authorizationEndpoint or
// tokenEndpoint is missing, so with both set the issuer is inert and can
// carry the public URL that Envoy Gateway v1.9.1's https validation requires.
// When discovery does run (ExternalURL unset), the issuer must stay
// in-cluster so the envoy-gateway controller never has to resolve a public
// hostname — that is what breaks private-domain and air-gapped clusters.
func TestBuildSecurityPolicySpec_KeycloakIssuerAndEndpointSplit(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	const internalRealm = "http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/nebari"

	tests := []struct {
		name                  string
		externalURL           string
		expectedIssuer        string
		expectedAuthorization *string
		expectedEndSession    *string
	}{
		{
			name:                  "ExternalURL set: issuer and browser endpoints public, token in-cluster",
			externalURL:           "https://keycloak.example.com",
			expectedIssuer:        "https://keycloak.example.com/realms/nebari",
			expectedAuthorization: ptr.To("https://keycloak.example.com/realms/nebari/protocol/openid-connect/auth"),
			expectedEndSession:    ptr.To("https://keycloak.example.com/realms/nebari/protocol/openid-connect/logout"),
		},
		{
			// Without an external URL the browser-facing endpoints are left
			// unset so Envoy Gateway falls back to OIDC discovery against the
			// in-cluster issuer; the token endpoint stays pinned in-cluster.
			name:           "ExternalURL unset: issuer in-cluster, only token override is set",
			externalURL:    "",
			expectedIssuer: internalRealm,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nebariApp := &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:  true,
						Provider: constants.ProviderKeycloak,
					},
				},
			}

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(nebariApp).
				Build()

			reconciler := &AuthReconciler{
				Client:   client,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			provider := &providers.KeycloakProvider{
				Config: config.KeycloakConfig{
					Realm:                  "nebari",
					IssuerServiceName:      "keycloak-keycloakx-http",
					IssuerServiceNamespace: "keycloak",
					IssuerServicePort:      8080,
					ExternalURL:            tt.externalURL,
				},
			}

			spec, err := reconciler.buildSecurityPolicySpec(context.Background(), nebariApp, provider)
			if err != nil {
				t.Fatalf("buildSecurityPolicySpec returned error: %v", err)
			}
			if spec.OIDC == nil {
				t.Fatal("OIDC config is nil")
			}

			p := spec.OIDC.Provider
			if p.Issuer != tt.expectedIssuer {
				t.Errorf("expected issuer %q, got %q", tt.expectedIssuer, p.Issuer)
			}
			discoverySuppressed := p.AuthorizationEndpoint != nil && p.TokenEndpoint != nil
			if discoverySuppressed != strings.HasPrefix(p.Issuer, "https://") {
				t.Errorf("issuer %q must be https exactly when discovery is suppressed (suppressed=%v)",
					p.Issuer, discoverySuppressed)
			}
			expectedToken := ptr.To(internalRealm + "/protocol/openid-connect/token")
			verifyOptionalEndpoint(t, "token", p.TokenEndpoint, expectedToken)
			verifyOptionalEndpoint(t, "authorization", p.AuthorizationEndpoint, tt.expectedAuthorization)
			verifyOptionalEndpoint(t, "endSession", p.EndSessionEndpoint, tt.expectedEndSession)
		})
	}
}

// TestBuildSecurityPolicySpec_ForwardAccessToken covers the forwardAccessToken
// passthrough in isolation. Kept separate from TestBuildSecurityPolicySpec
// to keep that table-driven test below the gocyclo complexity threshold.
func TestBuildSecurityPolicySpec_ForwardAccessToken(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	tests := []struct {
		name             string
		forwardAccessTok *bool
		want             *bool
	}{
		{
			name:             "true sets OIDC field to true",
			forwardAccessTok: ptr.To(true),
			want:             ptr.To(true),
		},
		{
			name:             "false sets OIDC field to false (explicit opt-out)",
			forwardAccessTok: ptr.To(false),
			want:             ptr.To(false),
		},
		{
			name:             "unset leaves OIDC field nil so Envoy default applies",
			forwardAccessTok: nil,
			want:             nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &AuthReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
				Scheme: scheme,
			}
			nebariApp := &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:            true,
						Provider:           constants.ProviderKeycloak,
						ForwardAccessToken: tt.forwardAccessTok,
					},
				},
			}
			provider := &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				clientID:  "test-client",
			}

			spec, err := r.buildSecurityPolicySpec(context.Background(), nebariApp, provider)
			if err != nil {
				t.Fatalf("buildSecurityPolicySpec returned error: %v", err)
			}
			if spec.OIDC == nil {
				t.Fatal("OIDC config is nil")
			}
			if !reflect.DeepEqual(spec.OIDC.ForwardAccessToken, tt.want) {
				got := "nil"
				if spec.OIDC.ForwardAccessToken != nil {
					got = fmt.Sprintf("%v", *spec.OIDC.ForwardAccessToken)
				}
				wantStr := "nil"
				if tt.want != nil {
					wantStr = fmt.Sprintf("%v", *tt.want)
				}
				t.Errorf("ForwardAccessToken = %s, want %s", got, wantStr)
			}
		})
	}
}

// TestBuildSecurityPolicySpec_KeycloakSplitEndpoints exercises the split-endpoint
// behavior end to end through the reconciler using a real KeycloakProvider (not the
// mock). A provider configured with both an in-cluster service and a public
// KEYCLOAK_EXTERNAL_URL must yield a SecurityPolicy whose back-channel Token
// endpoint stays in-cluster while the browser-facing Authorization and EndSession
// endpoints point at the public URL. Guards against a refactor of the
// override-application logic in reconciler.go silently diverging from the
// provider's GetEndpointOverrides (see #113).
func TestBuildSecurityPolicySpec_KeycloakSplitEndpoints(t *testing.T) {
	provider := &providers.KeycloakProvider{
		Config: config.KeycloakConfig{
			Realm:                  "nebari",
			IssuerServiceName:      "keycloak-keycloakx-http",
			IssuerServiceNamespace: "keycloak",
			IssuerServicePort:      80,
			IssuerContextPath:      "/auth",
			ExternalURL:            "https://keycloak.example.com/auth",
		},
	}

	nebariApp := &appsv1.NebariApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-app",
			Namespace: "demo",
		},
		Spec: appsv1.NebariAppSpec{
			Hostname: "test-app.example.com",
			Auth: &appsv1.AuthConfig{
				Enabled:  true,
				Provider: constants.ProviderKeycloak,
			},
		},
	}

	reconciler := &AuthReconciler{
		Recorder: record.NewFakeRecorder(10),
	}

	spec, err := reconciler.buildSecurityPolicySpec(context.Background(), nebariApp, provider)
	if err != nil {
		t.Fatalf("buildSecurityPolicySpec returned error: %v", err)
	}
	if spec.OIDC == nil {
		t.Fatal("OIDC config is nil")
	}

	// Token stays on the in-cluster service URL (port 80 + /auth, the keycloakx
	// layout); Authorization and EndSession move to the public ExternalURL host.
	// Full-URL assertions also guard the #136 issuer fix (port 80 and /auth prefix).
	verifyEndpointOverrides(t, &egv1alpha1.SecurityPolicy{Spec: spec}, providers.OIDCEndpointOverrides{
		Token:         ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:80/auth/realms/nebari/protocol/openid-connect/token"),
		Authorization: ptr.To("https://keycloak.example.com/auth/realms/nebari/protocol/openid-connect/auth"),
		EndSession:    ptr.To("https://keycloak.example.com/auth/realms/nebari/protocol/openid-connect/logout"),
	})

	// The SecurityPolicy issuer deliberately remains the in-cluster URL. Whether it
	// must instead track ExternalURL when Keycloak uses a public frontendUrl is the
	// open question tracked in #112; this assertion pins current behavior.
	if got, want := spec.OIDC.Provider.Issuer, "http://keycloak-keycloakx-http.keycloak.svc.cluster.local:80/auth/realms/nebari"; got != want {
		t.Errorf("issuer: expected %q, got %q", want, got)
	}
}

func TestReconcileAuth(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name                   string
		nebariApp              *appsv1.NebariApp
		existingSecret         *corev1.Secret
		existingSecurityPolicy *egv1alpha1.SecurityPolicy
		provider               *mockProvider
		expectedOverrides      providers.OIDCEndpointOverrides
		expectError            bool
		// validate runs additional assertions after reconciliation (optional)
		validate func(*testing.T, *mockProvider, *appsv1.NebariApp)
	}{
		{
			name: "Auth not enabled",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled: false,
					},
				},
			},
			expectError: false,
		},
		{
			name: "Auth disabled with pre-existing SecurityPolicy - deletes it",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled: false,
					},
				},
			},
			existingSecurityPolicy: &egv1alpha1.SecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      naming.SecurityPolicyName(&appsv1.NebariApp{ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"}}),
					Namespace: "default",
				},
			},
			expectError: false,
		},
		{
			name: "Auth enabled with valid config",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(false),
					},
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: false,
		},
		{
			name: "Auth enabled with explicit endpoint overrides",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(false),
					},
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			provider: &mockProvider{
				issuerURL: "https://keycloak.example.com/realms/test",
				endpointOverrides: providers.OIDCEndpointOverrides{
					Token:         ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/test/protocol/openid-connect/token"),
					Authorization: ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/test/protocol/openid-connect/auth"),
					EndSession:    ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/test/protocol/openid-connect/logout"),
				},
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectedOverrides: providers.OIDCEndpointOverrides{
				Token:         ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/test/protocol/openid-connect/token"),
				Authorization: ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/test/protocol/openid-connect/auth"),
				EndSession:    ptr.To("http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/test/protocol/openid-connect/logout"),
			},
			expectError: false,
		},
		{
			name: "Auth enabled without endpoint overrides (discovery)",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(false),
					},
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectedOverrides: providers.OIDCEndpointOverrides{},
			expectError:       false,
		},
		{
			name: "Auth enabled but secret missing",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(false),
					},
				},
			},
			existingSecret: nil,
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: true,
		},
		{
			name: "EnforceAtGateway false - SecurityPolicy not created",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:          true,
						Provider:         constants.ProviderKeycloak,
						ProvisionClient:  ptr.To(false),
						EnforceAtGateway: ptr.To(false),
					},
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: false,
		},
		{
			name: "EnforceAtGateway false with pre-existing SecurityPolicy - deletes it",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:          true,
						Provider:         constants.ProviderKeycloak,
						ProvisionClient:  ptr.To(false),
						EnforceAtGateway: ptr.To(false),
					},
				},
			},
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			existingSecurityPolicy: &egv1alpha1.SecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-security-policy",
					Namespace: "default",
				},
			},
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: false,
		},
		// --- Hash-guard tests ---
		{
			name: "Skip provisioning when hash matches and AuthReady=True",
			nebariApp: func() *appsv1.NebariApp {
				app := &appsv1.NebariApp{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-app",
						Namespace: "default",
					},
					Spec: appsv1.NebariAppSpec{
						Hostname: "test.example.com",
						Auth: &appsv1.AuthConfig{
							Enabled:         true,
							Provider:        constants.ProviderKeycloak,
							ProvisionClient: ptr.To(true),
						},
					},
				}
				// Pre-set a matching hash and AuthReady=True to trigger the skip path
				app.Status.AuthConfigHash = computeAuthConfigHash(app)
				app.Status.Conditions = []metav1.Condition{{
					Type:               appsv1.ConditionTypeAuthReady,
					Status:             metav1.ConditionTrue,
					Reason:             "AuthConfigured",
					LastTransitionTime: metav1.Now(),
				}}
				return app
			}(),
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: false,
			validate: func(t *testing.T, p *mockProvider, app *appsv1.NebariApp) {
				if p.provisionCount != 0 {
					t.Errorf("expected ProvisionClient to be skipped, called %d time(s)", p.provisionCount)
				}
			},
		},
		{
			name: "Re-provision when spec changes (hash mismatch)",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(true),
					},
				},
				Status: appsv1.NebariAppStatus{
					AuthConfigHash: "stale-hash-will-not-match",
					Conditions: []metav1.Condition{{
						Type:               appsv1.ConditionTypeAuthReady,
						Status:             metav1.ConditionTrue,
						Reason:             "AuthConfigured",
						LastTransitionTime: metav1.Now(),
					}},
				},
			},
			// No secret pre-created; validateAuthConfig will fail after provisioning
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: true, // validateAuthConfig fails (mock doesn't create the secret)
			validate: func(t *testing.T, p *mockProvider, app *appsv1.NebariApp) {
				if p.provisionCount != 1 {
					t.Errorf("expected ProvisionClient called once, got %d", p.provisionCount)
				}
				if app.Status.AuthConfigHash == "stale-hash-will-not-match" {
					t.Error("expected AuthConfigHash to be updated after provisioning")
				}
			},
		},
		{
			name: "Provision on first reconcile (no stored hash, AuthReady unset)",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(true),
					},
				},
			},
			// No secret; validateAuthConfig will fail but provisioning must run first
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: true,
			validate: func(t *testing.T, p *mockProvider, app *appsv1.NebariApp) {
				if p.provisionCount != 1 {
					t.Errorf("expected ProvisionClient called once on first reconcile, got %d", p.provisionCount)
				}
			},
		},
		{
			name: "Force re-provision via annotation overrides matching hash",
			nebariApp: func() *appsv1.NebariApp {
				app := &appsv1.NebariApp{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-app",
						Namespace: "default",
						Annotations: map[string]string{
							constants.AnnotationForceReprovision: "true",
						},
					},
					Spec: appsv1.NebariAppSpec{
						Hostname: "test.example.com",
						Auth: &appsv1.AuthConfig{
							Enabled:         true,
							Provider:        constants.ProviderKeycloak,
							ProvisionClient: ptr.To(true),
						},
					},
				}
				// Hash matches and AuthReady=True, but annotation forces re-provision
				app.Status.AuthConfigHash = computeAuthConfigHash(app)
				app.Status.Conditions = []metav1.Condition{{
					Type:               appsv1.ConditionTypeAuthReady,
					Status:             metav1.ConditionTrue,
					Reason:             "AuthConfigured",
					LastTransitionTime: metav1.Now(),
				}}
				return app
			}(),
			existingSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app-oidc-client",
					Namespace: "default",
				},
				Data: map[string][]byte{
					constants.ClientSecretKey: []byte("test-secret"),
				},
			},
			provider: &mockProvider{
				issuerURL:            "https://keycloak.example.com/realms/test",
				clientID:             "test-client",
				supportsProvisioning: true,
			},
			expectError: false,
			validate: func(t *testing.T, p *mockProvider, app *appsv1.NebariApp) {
				if p.provisionCount != 1 {
					t.Errorf("expected forced ProvisionClient called once, got %d", p.provisionCount)
				}
				if _, ok := app.Annotations[constants.AnnotationForceReprovision]; ok {
					t.Error("expected force-reprovision annotation to be cleared after reconcile")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.nebariApp)

			if tt.existingSecret != nil {
				builder = builder.WithObjects(tt.existingSecret)
			}
			if tt.existingSecurityPolicy != nil {
				builder = builder.WithObjects(tt.existingSecurityPolicy)
			}

			client := builder.Build()

			providers := map[string]providers.OIDCProvider{}
			if tt.provider != nil {
				providers[constants.ProviderKeycloak] = tt.provider
			}

			reconciler := &AuthReconciler{
				Client:    client,
				Scheme:    scheme,
				Recorder:  record.NewFakeRecorder(10),
				Providers: providers,
			}

			err := reconciler.ReconcileAuth(context.Background(), tt.nebariApp)

			if tt.expectError && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("expected no error, got: %v", err)
			}

			// If auth is disabled and there was a pre-existing SecurityPolicy, verify it was deleted
			if !tt.expectError && tt.nebariApp.Spec.Auth != nil && !tt.nebariApp.Spec.Auth.Enabled && tt.existingSecurityPolicy != nil {
				securityPolicy := &egv1alpha1.SecurityPolicy{}
				err := client.Get(context.Background(), types.NamespacedName{
					Name:      naming.SecurityPolicyName(tt.nebariApp),
					Namespace: tt.nebariApp.Namespace,
				}, securityPolicy)
				if err == nil {
					t.Error("expected SecurityPolicy to be deleted when auth is disabled, but it still exists")
				}
			}

			// If auth is enabled and no error, verify SecurityPolicy based on enforceAtGateway setting
			if !tt.expectError && tt.nebariApp.Spec.Auth != nil && tt.nebariApp.Spec.Auth.Enabled {
				securityPolicy := &egv1alpha1.SecurityPolicy{}
				err := client.Get(context.Background(), types.NamespacedName{
					Name:      naming.SecurityPolicyName(tt.nebariApp),
					Namespace: tt.nebariApp.Namespace,
				}, securityPolicy)

				if shouldEnforceAtGateway(tt.nebariApp.Spec.Auth) {
					if err != nil {
						t.Errorf("expected SecurityPolicy to be created, got error: %v", err)
					} else if securityPolicy.Spec.OIDC != nil {
						verifyEndpointOverrides(t, securityPolicy, tt.expectedOverrides)
					}
				} else {
					if err == nil {
						t.Error("expected SecurityPolicy to NOT be created when enforceAtGateway=false")
					}
				}
			}

			// Run additional per-test assertions if provided
			if tt.validate != nil {
				tt.validate(t, tt.provider, tt.nebariApp)
			}
		})
	}
}

func TestCleanupAuth(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)

	tests := []struct {
		name        string
		nebariApp   *appsv1.NebariApp
		provider    *mockProvider
		expectError bool
	}{
		{
			name: "Auth not enabled",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled: false,
					},
				},
			},
			expectError: false,
		},
		{
			name: "Cleanup with provisioning enabled",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(true),
					},
				},
			},
			provider: &mockProvider{
				supportsProvisioning: true,
				deleteError:          nil,
			},
			expectError: false,
		},
		{
			name: "Cleanup with delete error",
			nebariApp: &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: appsv1.NebariAppSpec{
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(true),
					},
				},
			},
			provider: &mockProvider{
				supportsProvisioning: true,
				deleteError:          errors.New("failed to delete client"),
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(tt.nebariApp).
				Build()

			providers := map[string]providers.OIDCProvider{}
			if tt.provider != nil {
				providers[constants.ProviderKeycloak] = tt.provider
			}

			reconciler := &AuthReconciler{
				Client:    client,
				Scheme:    scheme,
				Recorder:  record.NewFakeRecorder(10),
				Providers: providers,
			}

			err := reconciler.CleanupAuth(context.Background(), tt.nebariApp)

			if tt.expectError && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.expectError && err != nil {
				t.Errorf("expected no error, got: %v", err)
			}
		})
	}
}

// TestComputeAuthConfigHash verifies the hash function's sensitivity and stability.
// Each relevant spec field must produce a distinct hash when changed, and the hash
// must be stable (same input → same output regardless of slice ordering).
func TestComputeAuthConfigHash(t *testing.T) {
	base := &appsv1.NebariApp{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: appsv1.NebariAppSpec{
			Hostname: "app.example.com",
			Auth: &appsv1.AuthConfig{
				Provider:    constants.ProviderKeycloak,
				RedirectURI: "/oauth2/callback",
				Scopes:      []string{"openid", "profile"},
				Groups:      []string{"admins"},
			},
		},
	}

	baseHash := computeAuthConfigHash(base)

	t.Run("same spec produces same hash", func(t *testing.T) {
		same := base.DeepCopy()
		if computeAuthConfigHash(same) != baseHash {
			t.Error("expected identical spec to produce the same hash")
		}
	})

	t.Run("scope order does not change hash", func(t *testing.T) {
		reordered := base.DeepCopy()
		reordered.Spec.Auth.Scopes = []string{"profile", "openid"} // reversed
		if computeAuthConfigHash(reordered) != baseHash {
			t.Error("expected scope reordering to produce the same hash")
		}
	})

	t.Run("group order does not change hash", func(t *testing.T) {
		app := base.DeepCopy()
		app.Spec.Auth.Groups = []string{"viewers", "admins"}
		base2 := base.DeepCopy()
		base2.Spec.Auth.Groups = []string{"admins", "viewers"}
		if computeAuthConfigHash(app) != computeAuthConfigHash(base2) {
			t.Error("expected group reordering to produce the same hash")
		}
	})

	t.Run("different redirect URI changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.RedirectURI = "/auth/callback"
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected different redirectURI to produce a different hash")
		}
	})

	t.Run("adding a group changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.Groups = append(changed.Spec.Auth.Groups, "data-scientists")
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected added group to produce a different hash")
		}
	})

	t.Run("adding a scope changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.Scopes = append(changed.Spec.Auth.Scopes, "groups")
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected added scope to produce a different hash")
		}
	})

	t.Run("different hostname changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Hostname = "other.example.com"
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected different hostname to produce a different hash")
		}
	})

	t.Run("different namespace changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Namespace = "production"
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected different namespace to produce a different hash")
		}
	})

	t.Run("different provider changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.Provider = constants.ProviderGenericOIDC
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected different provider to produce a different hash")
		}
	})

	t.Run("adding keycloakConfig group changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.KeycloakConfig = &appsv1.KeycloakClientConfig{
			Groups: []appsv1.KeycloakGroup{{Name: "admins", Members: []string{"alice"}}},
		}
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected keycloakConfig change to produce a different hash")
		}
	})

	t.Run("enabling deviceFlowClient changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.DeviceFlowClient = &appsv1.DeviceFlowClientConfig{Enabled: true}
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected enabling deviceFlowClient to produce a different hash")
		}
		disabled := changed.DeepCopy()
		disabled.Spec.Auth.DeviceFlowClient.Enabled = false
		if computeAuthConfigHash(disabled) == computeAuthConfigHash(changed) {
			t.Error("expected disabling deviceFlowClient to produce a different hash")
		}
	})

	t.Run("issuerURL change (generic-oidc) changes hash", func(t *testing.T) {
		changed := base.DeepCopy()
		changed.Spec.Auth.IssuerURL = "https://accounts.google.com"
		if computeAuthConfigHash(changed) == baseHash {
			t.Error("expected different issuerURL to produce a different hash")
		}
	})
}

// TestReconcileAuth_SpecChangeCycle simulates a realistic reconcile lifecycle:
//  1. First reconcile: no stored hash, provisions and records the hash.
//  2. Second reconcile: spec unchanged, provisioning is skipped.
//  3. Spec mutation (redirect URI / group / scope): hash mismatches, provisions again.
//
// This validates the end-to-end guard behaviour for the changes described in #29.
func TestReconcileAuth_SpecChangeCycle(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	// Helper: build a reconciler with a pre-populated fake client secret so
	// validateAuthConfig passes after the mock ProvisionClient returns nil.
	newReconcilerWithSecret := func(app *appsv1.NebariApp) (*AuthReconciler, *mockProvider) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      naming.ClientSecretName(app),
				Namespace: app.Namespace,
			},
			Data: map[string][]byte{constants.ClientSecretKey: []byte("s3cr3t")},
		}
		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(app, secret).
			WithStatusSubresource(app).
			Build()
		provider := &mockProvider{
			issuerURL:            "https://keycloak.example.com/realms/test",
			clientID:             "test-app",
			supportsProvisioning: true,
		}
		return &AuthReconciler{
			Client:    fakeClient,
			Scheme:    scheme,
			Recorder:  record.NewFakeRecorder(32),
			Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: provider},
		}, provider
	}

	tests := []struct {
		name    string
		initial appsv1.AuthConfig
		mutate  func(*appsv1.AuthConfig)
	}{
		{
			name: "redirect URI change triggers re-provisioning",
			initial: appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
				RedirectURI:     "/oauth2/callback",
			},
			mutate: func(a *appsv1.AuthConfig) { a.RedirectURI = "/auth/callback" },
		},
		{
			name: "adding a group triggers re-provisioning",
			initial: appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
				Groups:          []string{"admins"},
			},
			mutate: func(a *appsv1.AuthConfig) {
				a.Groups = append(a.Groups, "data-scientists")
			},
		},
		{
			name: "adding a scope triggers re-provisioning",
			initial: appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
				Scopes:          []string{"openid", "profile"},
			},
			mutate: func(a *appsv1.AuthConfig) {
				a.Scopes = append(a.Scopes, "groups")
			},
		},
		{
			name: "enabling deviceFlowClient triggers re-provisioning",
			initial: appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
			},
			mutate: func(a *appsv1.AuthConfig) {
				a.DeviceFlowClient = &appsv1.DeviceFlowClientConfig{Enabled: true}
			},
		},
		{
			name: "disabling deviceFlowClient triggers re-provisioning",
			initial: appsv1.AuthConfig{
				Enabled:          true,
				Provider:         constants.ProviderKeycloak,
				ProvisionClient:  ptr.To(true),
				DeviceFlowClient: &appsv1.DeviceFlowClientConfig{Enabled: true},
			},
			mutate: func(a *appsv1.AuthConfig) { a.DeviceFlowClient.Enabled = false },
		},
		{
			name: "adding a keycloakConfig group member triggers re-provisioning",
			initial: appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
				KeycloakConfig: &appsv1.KeycloakClientConfig{
					Groups: []appsv1.KeycloakGroup{{Name: "admins", Members: []string{"alice"}}},
				},
			},
			mutate: func(a *appsv1.AuthConfig) {
				a.KeycloakConfig.Groups[0].Members = append(a.KeycloakConfig.Groups[0].Members, "bob")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth:     tt.initial.DeepCopy(),
				},
			}
			reconciler, provider := newReconcilerWithSecret(app)

			// --- Reconcile 1: first time, no stored hash ---
			if err := reconciler.ReconcileAuth(context.Background(), app); err != nil {
				t.Fatalf("reconcile 1 failed: %v", err)
			}
			if provider.provisionCount != 1 {
				t.Fatalf("reconcile 1: expected ProvisionClient called once, got %d", provider.provisionCount)
			}
			hashAfterFirst := app.Status.AuthConfigHash
			if hashAfterFirst == "" {
				t.Fatal("reconcile 1: expected AuthConfigHash to be set after provisioning")
			}

			// --- Reconcile 2: same spec, AuthReady=True → must skip ---
			if err := reconciler.ReconcileAuth(context.Background(), app); err != nil {
				t.Fatalf("reconcile 2 failed: %v", err)
			}
			if provider.provisionCount != 1 {
				t.Errorf("reconcile 2: expected provisioning to be skipped (count=1), got %d", provider.provisionCount)
			}

			// --- Spec mutation ---
			tt.mutate(app.Spec.Auth)

			// --- Reconcile 3: spec changed, hash mismatch → must re-provision ---
			if err := reconciler.ReconcileAuth(context.Background(), app); err != nil {
				t.Fatalf("reconcile 3 failed: %v", err)
			}
			if provider.provisionCount != 2 {
				t.Errorf("reconcile 3: expected ProvisionClient called again (count=2), got %d", provider.provisionCount)
			}
			if app.Status.AuthConfigHash == hashAfterFirst {
				t.Error("reconcile 3: expected AuthConfigHash to be updated after spec change")
			}

			// --- Reconcile 4: spec stable again → skip ---
			if err := reconciler.ReconcileAuth(context.Background(), app); err != nil {
				t.Fatalf("reconcile 4 failed: %v", err)
			}
			if provider.provisionCount != 2 {
				t.Errorf("reconcile 4: expected provisioning to be skipped again (count=2), got %d", provider.provisionCount)
			}
		})
	}
}

// TestIsIssuerRejected covers detection of Envoy Gateway v1.9.1's https
// validation on spec.oidc.provider.issuer, which drives the actionable hint
// appended to the SecurityPolicy reconcile error (#186).
func TestIsIssuerRejected(t *testing.T) {
	gk := schema.GroupKind{Group: "gateway.envoyproxy.io", Kind: "SecurityPolicy"}
	invalid := func(path *field.Path) error {
		return apierrors.NewInvalid(gk, "test-app-security", field.ErrorList{
			field.Invalid(path, "http://keycloak.keycloak.svc.cluster.local:8080/realms/nebari",
				"should match '^https://[^/?#@]+(/[^?#]*)?$'"),
		})
	}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "invalid issuer",
			err:  invalid(field.NewPath("spec", "oidc", "provider", "issuer")),
			want: true,
		},
		{
			name: "invalid on a different field",
			err:  invalid(field.NewPath("spec", "oidc", "redirectURL")),
			want: false,
		},
		{
			name: "non-validation error mentioning the issuer",
			err:  errors.New("spec.oidc.provider.issuer: connection refused"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isIssuerRejected(tt.err); got != tt.want {
				t.Errorf("isIssuerRejected() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestReconcileAuth_GroupsNotResolved covers a spec.auth.groups path that does
// not exist in Keycloak. The SecurityPolicy must still be created (a new app
// must never be served without OIDC), AuthReady must be False, and the next
// reconcile must provision again so creating the group later clears it.
func TestReconcileAuth_GroupsNotResolved(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	app := &appsv1.NebariApp{
		ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
		Spec: appsv1.NebariAppSpec{
			Hostname: "test.example.com",
			Auth: &appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
				Groups:          []string{"/does-not-exist"},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-app-oidc-client", Namespace: "default"},
		Data:       map[string][]byte{constants.ClientSecretKey: []byte("test-secret")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app, secret).Build()

	provider := &mockProvider{
		issuerURL:            "https://keycloak.example.com/realms/test",
		clientID:             "test-client",
		supportsProvisioning: true,
		provisionError:       &providers.GroupsNotResolvedError{Realm: "test", Paths: []string{"/does-not-exist"}},
	}
	reconciler := &AuthReconciler{
		Client:    k8sClient,
		Scheme:    scheme,
		Recorder:  record.NewFakeRecorder(10),
		Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: provider},
	}

	err := reconciler.ReconcileAuth(context.Background(), app)
	if !IsGroupsNotResolved(err) {
		t.Fatalf("expected a GroupsNotResolved error, got %v", err)
	}

	sp := &egv1alpha1.SecurityPolicy{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{
		Name: naming.SecurityPolicyName(app), Namespace: app.Namespace,
	}, sp); err != nil {
		t.Fatalf("expected SecurityPolicy to be created despite unresolved groups: %v", err)
	}
	if sp.Spec.OIDC == nil {
		t.Error("expected SecurityPolicy to configure OIDC")
	}

	cond := conditions.GetCondition(app, appsv1.ConditionTypeAuthReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1.ReasonGroupsNotResolved {
		t.Fatalf("expected AuthReady=False/%s, got %+v", appsv1.ReasonGroupsNotResolved, cond)
	}
	if !strings.Contains(cond.Message, "/does-not-exist") {
		t.Errorf("expected AuthReady message to name the missing path, got %q", cond.Message)
	}
	if app.Status.AuthConfigHash != "" {
		t.Errorf("expected AuthConfigHash to stay unset while groups are unresolved, got %q", app.Status.AuthConfigHash)
	}

	// The group is still missing: the next reconcile provisions again.
	if err := reconciler.ReconcileAuth(context.Background(), app); !IsGroupsNotResolved(err) {
		t.Fatalf("expected a GroupsNotResolved error on retry, got %v", err)
	}
	if provider.provisionCount != 2 {
		t.Fatalf("expected ProvisionClient to run on every reconcile while groups are unresolved, got %d calls", provider.provisionCount)
	}

	// The group now exists in Keycloak: AuthReady clears and the hash is stored.
	provider.provisionError = nil
	if err := reconciler.ReconcileAuth(context.Background(), app); err != nil {
		t.Fatalf("expected no error once the group exists, got %v", err)
	}
	if !conditions.IsConditionTrue(app, appsv1.ConditionTypeAuthReady) {
		t.Errorf("expected AuthReady=True once the group exists, got %+v", conditions.GetCondition(app, appsv1.ConditionTypeAuthReady))
	}
	if app.Status.AuthConfigHash != computeAuthConfigHash(app) {
		t.Error("expected AuthConfigHash to be stored once the group exists")
	}

	// Nothing changed since: provisioning is skipped again.
	if err := reconciler.ReconcileAuth(context.Background(), app); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if provider.provisionCount != 3 {
		t.Errorf("expected provisioning to be skipped once groups resolve, got %d calls", provider.provisionCount)
	}
}

// TestReconcileAuth_GroupsMappersRemoved covers provisioning that deleted groups
// mappers not declared in the NebariApp: a Warning event names them, and
// provisioning otherwise counts as done.
func TestReconcileAuth_GroupsMappersRemoved(t *testing.T) {
	removed := &providers.GroupsMappersRemovedError{Mappers: []string{"hand-hardcoded"}}
	tests := []struct {
		name            string
		provisionError  error
		wantNotResolved bool
	}{
		{name: "removed mappers only", provisionError: removed},
		{
			name:            "removed mappers and unresolved paths",
			provisionError:  errors.Join(removed, &providers.GroupsNotResolvedError{Realm: "test", Paths: []string{"/missing"}}),
			wantNotResolved: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			_ = appsv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			_ = rbacv1.AddToScheme(scheme)
			_ = egv1alpha1.AddToScheme(scheme)

			app := &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
				Spec: appsv1.NebariAppSpec{
					Hostname: "test.example.com",
					Auth: &appsv1.AuthConfig{
						Enabled:         true,
						Provider:        constants.ProviderKeycloak,
						ProvisionClient: ptr.To(true),
						Groups:          []string{"/finance"},
					},
				},
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "test-app-oidc-client", Namespace: "default"},
				Data:       map[string][]byte{constants.ClientSecretKey: []byte("test-secret")},
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app, secret).Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := &AuthReconciler{
				Client:   k8sClient,
				Scheme:   scheme,
				Recorder: recorder,
				Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: &mockProvider{
					issuerURL:            "https://keycloak.example.com/realms/test",
					clientID:             "test-client",
					supportsProvisioning: true,
					provisionError:       tt.provisionError,
				}},
			}

			err := reconciler.ReconcileAuth(context.Background(), app)
			if got := IsGroupsNotResolved(err); got != tt.wantNotResolved {
				t.Fatalf("IsGroupsNotResolved = %v, want %v (err: %v)", got, tt.wantNotResolved, err)
			}
			if !tt.wantNotResolved && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var events []string
			for len(recorder.Events) > 0 {
				events = append(events, <-recorder.Events)
			}
			wantPrefix := corev1.EventTypeWarning + " " + appsv1.EventReasonGroupsMappersRemoved + " "
			found := false
			for _, e := range events {
				if strings.HasPrefix(e, wantPrefix) && strings.Contains(e, "hand-hardcoded") {
					found = true
				}
			}
			if !found {
				t.Errorf("expected a %s Warning event naming the mapper, got %q", appsv1.EventReasonGroupsMappersRemoved, events)
			}

			cond := conditions.GetCondition(app, appsv1.ConditionTypeAuthReady)
			if tt.wantNotResolved {
				if cond == nil || cond.Reason != appsv1.ReasonGroupsNotResolved {
					t.Errorf("expected AuthReady reason %s, got %+v", appsv1.ReasonGroupsNotResolved, cond)
				}
				if app.Status.AuthConfigHash != "" {
					t.Errorf("expected AuthConfigHash to stay unset while groups are unresolved, got %q", app.Status.AuthConfigHash)
				}
				return
			}
			if cond == nil || cond.Status != metav1.ConditionTrue {
				t.Errorf("expected AuthReady=True, got %+v", cond)
			}
			if app.Status.AuthConfigHash != computeAuthConfigHash(app) {
				t.Error("expected AuthConfigHash to be stored after removing mappers")
			}
		})
	}
}

// TestReconcileAuth_ProvisioningErrorStillFails makes sure only the
// GroupsNotResolved error degrades; any other provisioning error still fails.
func TestReconcileAuth_ProvisioningErrorStillFails(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	app := &appsv1.NebariApp{
		ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
		Spec: appsv1.NebariAppSpec{
			Hostname: "test.example.com",
			Auth: &appsv1.AuthConfig{
				Enabled:         true,
				Provider:        constants.ProviderKeycloak,
				ProvisionClient: ptr.To(true),
				Groups:          []string{"/team"},
			},
		},
	}
	reconciler := &AuthReconciler{
		Client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).Build(),
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(10),
		Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: &mockProvider{
			supportsProvisioning: true,
			provisionError:       errors.New("keycloak unavailable"),
		}},
	}

	err := reconciler.ReconcileAuth(context.Background(), app)
	if err == nil || IsGroupsNotResolved(err) {
		t.Fatalf("expected a plain provisioning error, got %v", err)
	}
	cond := conditions.GetCondition(app, appsv1.ConditionTypeAuthReady)
	if cond == nil || cond.Reason != "ProvisioningFailed" {
		t.Errorf("expected AuthReady reason ProvisioningFailed, got %+v", cond)
	}
}

// legacyAuthConfigHash reproduces computeAuthConfigHash as it was before the
// groups claim format changed, so the test can prove every existing app
// reprovisions once on upgrade.
func legacyAuthConfigHash(t *testing.T, app *appsv1.NebariApp) string {
	t.Helper()
	auth := app.Spec.Auth
	scopes := append([]string(nil), auth.Scopes...)
	sort.Strings(scopes)
	groups := append([]string(nil), auth.Groups...)
	sort.Strings(groups)
	state := struct {
		Namespace      string                       `json:"namespace"`
		Name           string                       `json:"name"`
		Hostname       string                       `json:"hostname"`
		Provider       string                       `json:"provider"`
		RedirectURI    string                       `json:"redirectURI"`
		IssuerURL      string                       `json:"issuerURL"`
		Scopes         []string                     `json:"scopes"`
		Groups         []string                     `json:"groups"`
		SPAClient      *appsv1.SPAClientConfig      `json:"spaClient,omitempty"`
		KeycloakConfig *appsv1.KeycloakClientConfig `json:"keycloakConfig,omitempty"`
	}{app.Namespace, app.Name, app.Spec.Hostname, auth.Provider, auth.RedirectURI, auth.IssuerURL, scopes, groups, auth.SPAClient, auth.KeycloakConfig}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestComputeAuthConfigHash_Groups(t *testing.T) {
	app := func(groups ...string) *appsv1.NebariApp {
		return &appsv1.NebariApp{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
			Spec: appsv1.NebariAppSpec{
				Hostname: "app.example.com",
				Auth:     &appsv1.AuthConfig{Provider: constants.ProviderKeycloak, Scopes: []string{"openid"}, Groups: groups},
			},
		}
	}
	tests := []struct {
		name      string
		a, b      *appsv1.NebariApp
		wantEqual bool
	}{
		{name: "bare and path forms hash equal", a: app("finance"), b: app("/finance"), wantEqual: true},
		{name: "trailing slash hashes equal", a: app("/finance/"), b: app("/finance"), wantEqual: true},
		{name: "different groups hash differently", a: app("/finance"), b: app("/ops"), wantEqual: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := computeAuthConfigHash(tt.a) == computeAuthConfigHash(tt.b); got != tt.wantEqual {
				t.Errorf("hashes equal = %v, want %v", got, tt.wantEqual)
			}
		})
	}

	upgradeCases := []struct {
		name string
		app  *appsv1.NebariApp
	}{
		{name: "path groups", app: app("/finance")},
		{name: "no groups", app: app()},
	}
	for _, tt := range upgradeCases {
		t.Run("differs from pre-upgrade hash: "+tt.name, func(t *testing.T) {
			if computeAuthConfigHash(tt.app) == legacyAuthConfigHash(t, tt.app) {
				t.Error("hash matches the pre-upgrade hash, so the app would skip reprovisioning and keep its old mapper")
			}
		})
	}
}

// failingWrites returns interceptors that fail SecurityPolicy writes, Role
// creation and NebariApp listing with the given errors. A nil error leaves
// that call alone.
func failingWrites(policyErr, rbacErr, listErr error) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*egv1alpha1.SecurityPolicy); ok && policyErr != nil {
				return policyErr
			}
			if _, ok := obj.(*rbacv1.Role); ok && rbacErr != nil {
				return rbacErr
			}
			return cl.Create(ctx, obj, opts...)
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*appsv1.NebariAppList); ok && listErr != nil {
				return listErr
			}
			return cl.List(ctx, list, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*egv1alpha1.SecurityPolicy); ok && policyErr != nil {
				return policyErr
			}
			return cl.Update(ctx, obj, opts...)
		},
	}
}

// assertWraps fails the test if err does not wrap every non-nil cause.
func assertWraps(t *testing.T, err error, causes ...error) {
	t.Helper()
	for _, cause := range causes {
		if cause != nil && !errors.Is(err, cause) {
			t.Errorf("error %v does not wrap %v", err, cause)
		}
	}
}

func TestReconcileAuth_Groups(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	conflicting := &appsv1.KeycloakClientConfig{ProtocolMappers: []appsv1.KeycloakProtocolMapperConfig{{
		Name: "g", ProtocolMapper: "oidc-group-membership-mapper",
		Config: map[string]string{"claim.name": "groups", "full.path": "false", "access.token.claim": "true"},
	}}}

	tests := []struct {
		name           string
		auth           *appsv1.AuthConfig
		providerKey    string
		provisionError error
		existingPolicy bool
		wantErr        bool
		wantStatus     metav1.ConditionStatus
		wantReason     string
		wantPolicy     bool
		wantAllowRule  bool
		wantValues     []string
		noSecret       bool
		policyWriteErr error
		rbacWriteErr   error
		listErr        error
		forceReprov    bool
		// wantNotReady is the reason GroupsNotReadyReason must report for the
		// returned error; empty means it must report none.
		wantNotReady string
	}{
		{
			name:        "gateway mode: allow rule and AuthConfigured",
			auth:        &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}},
			providerKey: constants.ProviderKeycloak,
			wantStatus:  metav1.ConditionTrue, wantReason: "AuthConfigured", wantPolicy: true, wantAllowRule: true,
		},
		{
			name:           "group sync fails: enforced policy still written over the old one",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"/missing"}},
			providerKey:    constants.ProviderKeycloak,
			provisionError: errors.New("failed to sync groups: group path \"/missing\" not found"),
			existingPolicy: true,
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: "ProvisioningFailed", wantPolicy: true, wantAllowRule: true,
			wantValues: []string{"/missing"},
		},
		{
			name:        "generic-oidc with groups: deny all and GroupsRequireKeycloak",
			auth:        &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderGenericOIDC, ProvisionClient: ptr.To(false), Groups: []string{"finance"}},
			providerKey: constants.ProviderGenericOIDC,
			wantStatus:  metav1.ConditionFalse, wantReason: appsv1.ReasonGroupsRequireKeycloak, wantPolicy: true, wantErr: true,
			wantNotReady: appsv1.ReasonGroupsRequireKeycloak,
		},
		{
			name:        "conflicting mapper: deny all and GroupsClaimConflict",
			auth:        &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}, KeycloakConfig: conflicting},
			providerKey: constants.ProviderKeycloak,
			wantStatus:  metav1.ConditionFalse, wantReason: appsv1.ReasonGroupsClaimConflict, wantPolicy: true, wantErr: true,
			wantNotReady: appsv1.ReasonGroupsClaimConflict,
		},
		{
			name:        "groups that normalize to nothing: deny all and GroupsEmpty",
			auth:        &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"/", "  "}},
			providerKey: constants.ProviderKeycloak,
			wantStatus:  metav1.ConditionFalse, wantReason: appsv1.ReasonGroupsEmpty, wantPolicy: true, wantErr: true,
			wantNotReady: appsv1.ReasonGroupsEmpty,
		},
		{
			name:           "enforced by the application with missing paths: GroupsNotResolved",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"/missing"}, EnforceAtGateway: ptr.To(false)},
			providerKey:    constants.ProviderKeycloak,
			provisionError: &providers.GroupsNotResolvedError{Realm: "nebari", Paths: []string{"/missing"}},
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: appsv1.ReasonGroupsNotResolved, wantPolicy: false,
			wantNotReady: appsv1.ReasonGroupsNotResolved,
		},
		{
			name:           "validation fails: enforced policy still written over the old one",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(false), Groups: []string{"finance"}},
			providerKey:    constants.ProviderKeycloak,
			noSecret:       true,
			existingPolicy: true,
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: "ValidationFailed", wantPolicy: true, wantAllowRule: true,
		},
		{
			name:           "provisioning unsupported: deny all written over the old policy",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderGenericOIDC, Groups: []string{"finance"}},
			providerKey:    constants.ProviderGenericOIDC,
			existingPolicy: true,
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: "ProvisioningNotSupported", wantPolicy: true,
		},
		{
			name:           "claim conflict and provisioning failure: deny all written",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}, KeycloakConfig: conflicting},
			providerKey:    constants.ProviderKeycloak,
			provisionError: errors.New("keycloak unavailable"),
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: "ProvisioningFailed", wantPolicy: true,
		},
		{
			name:           "provisioning and policy write both fail: both errors returned",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}},
			providerKey:    constants.ProviderKeycloak,
			provisionError: errors.New("keycloak unavailable"),
			policyWriteErr: errors.New("apiserver rejected policy"),
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: "ProvisioningFailed", wantPolicy: false,
		},
		{
			name:           "RBAC write fails: enforced policy still written over the old one",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}},
			providerKey:    constants.ProviderKeycloak,
			rbacWriteErr:   errors.New("apiserver rejected role"),
			existingPolicy: true,
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: "RBACFailed", wantPolicy: true, wantAllowRule: true,
		},
		{
			name: "token exchange fails: enforced policy still written over the old one",
			auth: &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"},
				TokenExchange: &appsv1.TokenExchangeConfig{Enabled: true}},
			providerKey:    constants.ProviderKeycloak,
			listErr:        errors.New("apiserver list failed"),
			existingPolicy: true,
			wantErr:        true,
			wantStatus:     metav1.ConditionFalse, wantReason: appsv1.ReasonTokenExchangeFailed, wantPolicy: true, wantAllowRule: true,
		},
		{
			// The app is not stored in the fake client, so clearing the annotation fails.
			// That path sets no condition, so wantReason is empty.
			name:           "clearing force-reprovision annotation fails: enforced policy still written",
			auth:           &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}},
			providerKey:    constants.ProviderKeycloak,
			forceReprov:    true,
			existingPolicy: true,
			wantErr:        true,
			wantPolicy:     true, wantAllowRule: true,
		},
		{
			name:        "enforceAtGateway false: no policy and GroupsEnforcedByApplication",
			auth:        &appsv1.AuthConfig{Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"}, EnforceAtGateway: ptr.To(false)},
			providerKey: constants.ProviderKeycloak,
			wantStatus:  metav1.ConditionTrue, wantReason: appsv1.ReasonGroupsEnforcedByApplication, wantPolicy: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &appsv1.NebariApp{
				ObjectMeta: metav1.ObjectMeta{Name: "finance-dash", Namespace: "finance"},
				Spec:       appsv1.NebariAppSpec{Hostname: "dash.example.com", Auth: tt.auth},
			}
			if tt.forceReprov {
				app.Annotations = map[string]string{constants.AnnotationForceReprovision: "true"}
			}
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: naming.ClientSecretName(app), Namespace: "finance"},
				Data:       map[string][]byte{constants.ClientSecretKey: []byte("s")},
			}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if !tt.noSecret {
				builder = builder.WithObjects(secret)
			}
			if tt.policyWriteErr != nil || tt.rbacWriteErr != nil || tt.listErr != nil {
				builder = builder.WithInterceptorFuncs(failingWrites(tt.policyWriteErr, tt.rbacWriteErr, tt.listErr))
			}
			if tt.existingPolicy {
				builder = builder.WithObjects(&egv1alpha1.SecurityPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: naming.SecurityPolicyName(app), Namespace: "finance"},
					Spec:       egv1alpha1.SecurityPolicySpec{OIDC: &egv1alpha1.OIDC{}},
				})
			}
			c := builder.Build()
			provider := &mockProvider{
				issuerURL: "https://kc.example.com/realms/nebari", clientID: "c", jwksURL: "http://kc/certs",
				supportsProvisioning: tt.providerKey == constants.ProviderKeycloak, provisionError: tt.provisionError,
			}
			r := &AuthReconciler{
				Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20),
				Providers: map[string]providers.OIDCProvider{tt.providerKey: provider},
			}

			err := r.ReconcileAuth(context.Background(), app)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReconcileAuth() error = %v, wantErr %v", err, tt.wantErr)
			}
			assertWraps(t, err, tt.provisionError, tt.policyWriteErr, tt.rbacWriteErr, tt.listErr)
			if got, _ := GroupsNotReadyReason(err); got != tt.wantNotReady {
				t.Errorf("GroupsNotReadyReason() = %q, want %q", got, tt.wantNotReady)
			}

			cond := conditions.GetCondition(app, appsv1.ConditionTypeAuthReady)
			if tt.wantReason == "" {
				if cond != nil {
					t.Errorf("AuthReady = %+v, want no condition", cond)
				}
			} else if cond == nil || cond.Status != tt.wantStatus || cond.Reason != tt.wantReason {
				t.Errorf("AuthReady = %+v, want status %s reason %s", cond, tt.wantStatus, tt.wantReason)
			}

			sp := &egv1alpha1.SecurityPolicy{}
			getErr := c.Get(context.Background(), types.NamespacedName{Name: naming.SecurityPolicyName(app), Namespace: "finance"}, sp)
			if tt.wantPolicy != (getErr == nil) {
				t.Fatalf("policy exists = %v, want %v (get error %v)", getErr == nil, tt.wantPolicy, getErr)
			}
			if !tt.wantPolicy {
				return
			}
			if sp.Spec.Authorization == nil || sp.Spec.Authorization.DefaultAction == nil ||
				*sp.Spec.Authorization.DefaultAction != egv1alpha1.AuthorizationActionDeny {
				t.Fatalf("authorization = %+v, want defaultAction Deny", sp.Spec.Authorization)
			}
			if gotAllow := len(sp.Spec.Authorization.Rules) > 0; gotAllow != tt.wantAllowRule {
				t.Errorf("allow rule present = %v, want %v", gotAllow, tt.wantAllowRule)
			}
			if tt.wantValues != nil {
				rule := sp.Spec.Authorization.Rules[0]
				if rule.Principal.JWT == nil || len(rule.Principal.JWT.Claims) != 2 ||
					!reflect.DeepEqual(rule.Principal.JWT.Claims[0].Values, tt.wantValues) {
					t.Errorf("allow rule claims = %+v, want values %v", rule.Principal.JWT, tt.wantValues)
				}
			}
		})
	}
}

// TestReconcileAuth_DenyAllReasonOutranksGroupsNotResolved checks that a
// deny-all groups mode is reported ahead of GroupsNotResolved. Creating the
// missing group would not let anyone in, so the condition must not suggest it.
func TestReconcileAuth_DenyAllReasonOutranksGroupsNotResolved(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	app := &appsv1.NebariApp{
		ObjectMeta: metav1.ObjectMeta{Name: "finance-dash", Namespace: "finance"},
		Spec: appsv1.NebariAppSpec{Hostname: "dash.example.com", Auth: &appsv1.AuthConfig{
			Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true),
			Groups: []string{"/missing"},
			KeycloakConfig: &appsv1.KeycloakClientConfig{ProtocolMappers: []appsv1.KeycloakProtocolMapperConfig{{
				Name: "g", ProtocolMapper: "oidc-group-membership-mapper",
				Config: map[string]string{"claim.name": "groups", "full.path": "false", "access.token.claim": "true"},
			}}},
		}},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.ClientSecretName(app), Namespace: "finance"},
		Data:       map[string][]byte{constants.ClientSecretKey: []byte("s")},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	provider := &mockProvider{
		issuerURL: "https://kc.example.com/realms/nebari", clientID: "c", jwksURL: "http://kc/certs",
		supportsProvisioning: true,
		provisionError:       &providers.GroupsNotResolvedError{Realm: "nebari", Paths: []string{"/missing"}},
	}
	r := &AuthReconciler{
		Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20),
		Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: provider},
	}

	err := r.ReconcileAuth(context.Background(), app)
	if err == nil || IsGroupsNotResolved(err) {
		t.Fatalf("expected a deny-all error that is not GroupsNotResolved, got %v", err)
	}
	cond := conditions.GetCondition(app, appsv1.ConditionTypeAuthReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1.ReasonGroupsClaimConflict {
		t.Fatalf("AuthReady = %+v, want False/%s", cond, appsv1.ReasonGroupsClaimConflict)
	}
	if app.Status.AuthConfigHash != "" {
		t.Errorf("expected AuthConfigHash to stay unset while groups are unresolved, got %q", app.Status.AuthConfigHash)
	}
	sp := &egv1alpha1.SecurityPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: naming.SecurityPolicyName(app), Namespace: "finance"}, sp); err != nil {
		t.Fatalf("expected a SecurityPolicy: %v", err)
	}
	if sp.Spec.Authorization == nil || sp.Spec.Authorization.DefaultAction == nil ||
		*sp.Spec.Authorization.DefaultAction != egv1alpha1.AuthorizationActionDeny || len(sp.Spec.Authorization.Rules) != 0 {
		t.Errorf("authorization = %+v, want deny-all with no allow rules", sp.Spec.Authorization)
	}
}

// TestReconcileAuth_GroupsRemovedClearsEnforcement checks that removing
// spec.auth.groups from an app that enforced them at the gateway drops the
// jwt provider, the authorization block and the pinned cookie name. Keeping
// any of them would leave every user of the app locked out.
func TestReconcileAuth_GroupsRemovedClearsEnforcement(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	app := &appsv1.NebariApp{
		ObjectMeta: metav1.ObjectMeta{Name: "finance-dash", Namespace: "finance"},
		Spec: appsv1.NebariAppSpec{Hostname: "dash.example.com", Auth: &appsv1.AuthConfig{
			Enabled: true, Provider: constants.ProviderKeycloak, ProvisionClient: ptr.To(true), Groups: []string{"finance"},
		}},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: naming.ClientSecretName(app), Namespace: "finance"},
		Data:       map[string][]byte{constants.ClientSecretKey: []byte("s")},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	r := &AuthReconciler{
		Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20),
		Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: &mockProvider{
			issuerURL: "https://kc.example.com/realms/nebari", clientID: "c", jwksURL: "http://kc/certs", supportsProvisioning: true,
		}},
	}
	getPolicy := func() *egv1alpha1.SecurityPolicy {
		t.Helper()
		sp := &egv1alpha1.SecurityPolicy{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: naming.SecurityPolicyName(app), Namespace: "finance"}, sp); err != nil {
			t.Fatalf("failed to get SecurityPolicy: %v", err)
		}
		return sp
	}

	if err := r.ReconcileAuth(context.Background(), app); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if sp := getPolicy(); sp.Spec.Authorization == nil || sp.Spec.JWT == nil || sp.Spec.OIDC.CookieNames == nil {
		t.Fatalf("with groups set, expected authorization, jwt and cookieNames, got %+v", sp.Spec)
	}

	app.Spec.Auth.Groups = nil
	if err := r.ReconcileAuth(context.Background(), app); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	sp := getPolicy()
	if sp.Spec.Authorization != nil {
		t.Errorf("authorization = %+v, want nil after groups are removed", sp.Spec.Authorization)
	}
	if sp.Spec.JWT != nil {
		t.Errorf("jwt = %+v, want nil after groups are removed", sp.Spec.JWT)
	}
	if sp.Spec.OIDC == nil || sp.Spec.OIDC.CookieNames != nil {
		t.Errorf("oidc.cookieNames = %+v, want nil after groups are removed", sp.Spec.OIDC)
	}
}

// TestReconcileAuth_TokenExchangeTurnedOff walks token exchange on and off and
// checks that turning it off removes it from the provider exactly once, and
// that an app that never enabled it never reaches CleanupTokenExchange.
func TestReconcileAuth_TokenExchangeTurnedOff(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = egv1alpha1.AddToScheme(scheme)

	setup := func(t *testing.T, tokenExchange *appsv1.TokenExchangeConfig) (*AuthReconciler, *mockProvider, *record.FakeRecorder, *appsv1.NebariApp) {
		t.Helper()
		app := &appsv1.NebariApp{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "default"},
			Spec: appsv1.NebariAppSpec{
				Hostname: "test.example.com",
				Auth: &appsv1.AuthConfig{
					Enabled:       true,
					Provider:      constants.ProviderKeycloak,
					TokenExchange: tokenExchange,
				},
			},
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: naming.ClientSecretName(app), Namespace: app.Namespace},
			Data:       map[string][]byte{constants.ClientSecretKey: []byte("s3cr3t")},
		}
		provider := &mockProvider{
			issuerURL:            "https://keycloak.example.com/realms/test",
			clientID:             "default-test-app",
			supportsProvisioning: true,
		}
		recorder := record.NewFakeRecorder(32)
		reconciler := &AuthReconciler{
			Client:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(app, secret).WithStatusSubresource(app).Build(),
			Scheme:    scheme,
			Recorder:  recorder,
			Providers: map[string]providers.OIDCProvider{constants.ProviderKeycloak: provider},
		}
		return reconciler, provider, recorder, app
	}
	reconcile := func(t *testing.T, r *AuthReconciler, app *appsv1.NebariApp) {
		t.Helper()
		if err := r.ReconcileAuth(context.Background(), app); err != nil {
			t.Fatalf("ReconcileAuth: %v", err)
		}
	}
	hasEvent := func(recorder *record.FakeRecorder, reason string) bool {
		found := false
		for len(recorder.Events) > 0 {
			if strings.Contains(<-recorder.Events, reason) {
				found = true
			}
		}
		return found
	}

	t.Run("turning it off removes it once", func(t *testing.T) {
		r, provider, recorder, app := setup(t, &appsv1.TokenExchangeConfig{Enabled: true})

		reconcile(t, r, app)
		if !app.Status.TokenExchangeConfigured {
			t.Fatal("expected status.tokenExchangeConfigured after enabling token exchange")
		}

		app.Spec.Auth.TokenExchange.Enabled = false
		reconcile(t, r, app)
		if provider.cleanupTECount != 1 {
			t.Fatalf("CleanupTokenExchange calls = %d, want 1", provider.cleanupTECount)
		}
		if app.Status.TokenExchangeConfigured {
			t.Error("expected status.tokenExchangeConfigured to be cleared after removal")
		}
		if !hasEvent(recorder, appsv1.EventReasonTokenExchangeRemoved) {
			t.Errorf("expected a %s event", appsv1.EventReasonTokenExchangeRemoved)
		}

		reconcile(t, r, app)
		if provider.cleanupTECount != 1 {
			t.Errorf("CleanupTokenExchange calls after a steady reconcile = %d, want 1", provider.cleanupTECount)
		}
	})

	t.Run("removing the block removes it", func(t *testing.T) {
		r, provider, _, app := setup(t, &appsv1.TokenExchangeConfig{Enabled: true})
		reconcile(t, r, app)

		app.Spec.Auth.TokenExchange = nil
		reconcile(t, r, app)
		if provider.cleanupTECount != 1 {
			t.Errorf("CleanupTokenExchange calls = %d, want 1", provider.cleanupTECount)
		}
	})

	t.Run("never enabled never cleans up", func(t *testing.T) {
		r, provider, _, app := setup(t, nil)
		reconcile(t, r, app)
		reconcile(t, r, app)
		if provider.cleanupTECount != 0 {
			t.Errorf("CleanupTokenExchange calls = %d, want 0", provider.cleanupTECount)
		}
		if app.Status.TokenExchangeConfigured {
			t.Error("expected status.tokenExchangeConfigured to stay false")
		}
	})

	t.Run("failed removal keeps AuthReady false, warns and retries", func(t *testing.T) {
		r, provider, recorder, app := setup(t, &appsv1.TokenExchangeConfig{Enabled: true})
		reconcile(t, r, app)

		app.Spec.Auth.TokenExchange.Enabled = false
		provider.cleanupTEError = errors.New("keycloak unavailable")
		if err := r.ReconcileAuth(context.Background(), app); err == nil {
			t.Fatal("expected an error when token exchange cannot be removed")
		}
		cond := conditions.GetCondition(app, appsv1.ConditionTypeAuthReady)
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != appsv1.ReasonTokenExchangeCleanupFailed {
			t.Fatalf("AuthReady = %+v, want False/%s", cond, appsv1.ReasonTokenExchangeCleanupFailed)
		}
		if !app.Status.TokenExchangeConfigured {
			t.Fatal("expected status.tokenExchangeConfigured to stay set so the removal is retried")
		}
		if want := corev1.EventTypeWarning + " " + appsv1.ReasonTokenExchangeCleanupFailed; !hasEvent(recorder, want) {
			t.Errorf("expected a %q event", want)
		}

		provider.cleanupTEError = nil
		reconcile(t, r, app)
		if provider.cleanupTECount != 2 || app.Status.TokenExchangeConfigured {
			t.Errorf("after retry: calls = %d, configured = %v; want 2, false", provider.cleanupTECount, app.Status.TokenExchangeConfigured)
		}
	})
}
