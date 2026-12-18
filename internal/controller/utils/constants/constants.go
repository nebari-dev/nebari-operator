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

package constants

// Gateway configuration constants
// These match the foundational infrastructure setup via ArgoCD
const (
	// PublicGatewayName is the name of the public-facing gateway
	// Corresponds to the nebari-gateway Gateway resource in envoy-gateway-system
	PublicGatewayName = "nebari-gateway"

	// InternalGatewayName is the name of the internal gateway (if deployed)
	InternalGatewayName = "nebari-internal-gateway"

	// GatewayNamespace is the namespace where gateways are deployed
	GatewayNamespace = "envoy-gateway-system"

	// GatewayClassName is the GatewayClass used by the gateway
	GatewayClassName = "envoy-gateway"

	// DefaultTLSSecretName is the wildcard certificate used by the gateway
	// This corresponds to the nebari-gateway-tls secret created by cert-manager
	DefaultTLSSecretName = "nebari-gateway-tls"

	// SharedHTTPSListenerName is the SectionName of the shared HTTPS listener on
	// the public Gateway. Cross-repo convention with nebari-infrastructure-core,
	// which creates this listener; the TLS reconciler reads its port from it so
	// per-app listeners follow the infrastructure-configured HTTPS port.
	SharedHTTPSListenerName = "https"
)

// Resource naming suffixes
const (
	// HTTPRouteSuffix is appended to NebariApp name for HTTPRoute resources
	HTTPRouteSuffix = "route"

	// PublicHTTPRouteSuffix is appended to NebariApp name for public (unauthenticated) HTTPRoute resources
	PublicHTTPRouteSuffix = "public-route"

	// SecurityPolicySuffix is appended to NebariApp name for SecurityPolicy resources
	SecurityPolicySuffix = "security"

	// CertificateSuffix is appended to NebariApp name for Certificate resources
	CertificateSuffix = "cert"

	// CertificateSecretSuffix is appended to NebariApp name for TLS secret resources
	CertificateSecretSuffix = "tls"

	// ClientSecretSuffix is appended to NebariApp name for OIDC client secret resources
	ClientSecretSuffix = "oidc-client"
)

// Annotation constants
const (
	// AnnotationForceReprovision can be set on a NebariApp to force OIDC client
	// re-provisioning on the next reconcile cycle, even when the auth config hash
	// is unchanged. The annotation is automatically removed once re-provisioning
	// completes. Any non-empty value triggers a forced reprovision.
	AnnotationForceReprovision = "nebari.dev/force-reprovision"
)

// Auth/OIDC provider constants
const (
	// ProviderKeycloak identifies the Keycloak OIDC provider
	ProviderKeycloak = "keycloak"

	// ProviderGenericOIDC identifies a generic OIDC provider
	ProviderGenericOIDC = "generic-oidc"

	// DefaultOAuthCallbackPath is the default OAuth2 callback path used by Envoy Gateway
	DefaultOAuthCallbackPath = "/oauth2/callback"

	// DefaultLogoutPath is the default logout path
	DefaultLogoutPath = "/logout"

	// DefaultKeycloakNamespace is the namespace where Keycloak is deployed
	DefaultKeycloakNamespace = "keycloak"

	// DefaultKeycloakServiceName is the service name for Keycloak
	// This matches the service created by codecentric/keycloakx Helm chart
	DefaultKeycloakServiceName = "keycloak-keycloakx-http"

	// DefaultKeycloakServicePort is the HTTP port for Keycloak service
	DefaultKeycloakServicePort = 8080

	// DefaultKeycloakContextPath is the HTTP context path for Keycloak.
	// Empty string means root path, which is the default for Keycloak 26+.
	// Set KEYCLOAK_ISSUER_CONTEXT_PATH="/auth" for older Keycloak versions.
	DefaultKeycloakContextPath = ""
)

// Secret keys
const (
	// ClientSecretKey is the key name for OIDC client secret data
	ClientSecretKey = "client-secret"

	// SPAClientIDKey is the key name for SPA client ID data
	// Used to store the public client ID for browser-based SPAs
	SPAClientIDKey = "spa-client-id"

	// ClientIDKey is the key name for the OIDC client ID
	ClientIDKey = "client-id"

	// DeviceClientIDKey is the key name for device flow client ID data
	DeviceClientIDKey = "device-client-id"

	// IssuerURLKey is the key name for the external OIDC issuer URL
	IssuerURLKey = "issuer-url"
)

// Finalizers
const (
	// NebariAppFinalizer is the finalizer added to NebariApp resources
	NebariAppFinalizer = "apps.nebari.dev/finalizer"
)
