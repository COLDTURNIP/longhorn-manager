package api

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// shippedRolesManifestFile is the generated manifest of the shipped roles in
// the repository, next to the permission document.
const shippedRolesManifestFile = "roles.yaml"

func TestAuthShippedRolesManifestIsUpToDate(t *testing.T) {
	generated := shippedRolesManifest()

	if os.Getenv(permissionDocumentUpdateEnv) != "" {
		require.NoError(t, os.WriteFile(shippedRolesManifestFile, []byte(generated), 0o644))
		return
	}

	committed, err := os.ReadFile(shippedRolesManifestFile)
	require.NoError(t, err)
	assert.Equal(t, string(committed), generated,
		"api/%v is out of date with shippedRoles; regenerate it with %v=1 go test ./api -run %v",
		shippedRolesManifestFile, permissionDocumentUpdateEnv, t.Name())
}

// decodeClusterRoles reads every document of a manifest as a ClusterRole.
func decodeClusterRoles(t *testing.T, manifest string) []rbacv1.ClusterRole {
	t.Helper()

	decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	var roles []rbacv1.ClusterRole
	for {
		var role rbacv1.ClusterRole
		err := decoder.Decode(&role)
		if errors.Is(err, io.EOF) {
			return roles
		}
		require.NoError(t, err)
		roles = append(roles, role)
	}
}

func TestAuthShippedRolesManifestHoldsTheRoles(t *testing.T) {
	roles := decodeClusterRoles(t, shippedRolesManifest())
	require.Len(t, roles, len(shippedRoles))

	for i, role := range shippedRoles {
		t.Run(role.name, func(t *testing.T) {
			decoded := roles[i]
			assert.Equal(t, "rbac.authorization.k8s.io/v1", decoded.APIVersion)
			assert.Equal(t, "ClusterRole", decoded.Kind)
			assert.Equal(t, role.name, decoded.Name)
			assert.Empty(t, decoded.Labels, "labels are the chart's")
			assert.Empty(t, decoded.AggregationRule)

			require.Len(t, decoded.Rules, len(role.rules))
			for j, rule := range role.rules {
				assert.Equal(t, rbacv1.PolicyRule{
					APIGroups: []string{rule.group},
					Resources: rule.resources,
					Verbs:     rule.verbs,
				}, decoded.Rules[j])
			}
		})
	}
}

func TestAuthPermissionDocumentStatesTheRiskOfTheUIBinding(t *testing.T) {
	document := testRegistry(t).permissionDocument()
	_, section, found := strings.Cut(document, "\n### Longhorn UI\n")
	require.True(t, found)
	section, _, _ = strings.Cut(section, "\n## ")
	section = strings.Join(strings.Fields(section), " ")

	for _, statement := range []string{
		"binds the ServiceAccount of the Longhorn UI to `longhorn-edit` with a ClusterRoleBinding",
		"administration-equivalent",
		"reading every Secret of the cluster",
		"everyone who can reach the UI acts with this role",
	} {
		assert.Contains(t, section, statement)
	}
}
