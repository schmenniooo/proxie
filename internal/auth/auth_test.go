package auth_test

import (
	"testing"

	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tenants() map[string]config.Tenant {
	return map[string]config.Tenant{
		"acme": {Name: "acme", Keys: []string{"acme-old", "acme-new"}},
		"beta": {Name: "beta", Keys: []string{"beta-key"}},
	}
}

func TestAdminTokenAllowsOnlyTheConfiguredToken(t *testing.T) {
	token, err := auth.NewAdminToken("  admin-secret  ")
	require.NoError(t, err)

	assert.True(t, token.Allows("admin-secret"))
	for _, got := range []string{"", "admin-secret ", "Admin-secret", "acme-key"} {
		assert.False(t, token.Allows(got), "%q", got)
	}
	assert.False(t, (*auth.AdminToken)(nil).Allows("admin-secret"))
}

func TestNewAdminTokenRejectsEmpty(t *testing.T) {
	_, err := auth.NewAdminToken("  ")
	require.Error(t, err)
}

func TestLookupResolvesTenant(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	for key, want := range map[string]string{"acme-old": "acme", "acme-new": "acme", "beta-key": "beta"} {
		tenant, ok := a.Lookup(key)
		assert.True(t, ok, key)
		assert.Equal(t, want, tenant.Name, key)
	}
}

func TestLookupRejectsUnknownAndEmptyKeys(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	for _, key := range []string{"", "nope", "acme-old ", "ACME-OLD"} {
		_, ok := a.Lookup(key)
		assert.False(t, ok, "%q", key)
	}
}

func TestIdentityMapsCallerToCustomerAndAgent(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	for key, tenant := range map[string]string{"acme-old": "acme", "acme-new": "acme", "beta-key": "beta"} {
		id, ok := a.Identity(key)
		require.True(t, ok, key)
		assert.Equal(t, auth.Identity{TenantID: tenant, AgentID: tenant}, id, key)
		assert.Equal(t, map[string]string{"tenant_id": tenant, "agent_id": tenant}, id.Meta(), key)
	}
}

func TestIdentityRejectsUnknownAndEmptyKeys(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	for _, key := range []string{"", "nope", "beta-key "} {
		_, ok := a.Identity(key)
		assert.False(t, ok, "%q", key)
	}
	_, ok := (*auth.Authenticator)(nil).Identity("acme-old")
	assert.False(t, ok)
}

func TestReplaceFollowsCreateRotateAndRevoke(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	created := tenants()
	created["gamma"] = config.Tenant{Name: "gamma", Keys: []string{"gamma-key"}}
	require.NoError(t, a.Replace(created))

	id, ok := a.Identity("gamma-key")
	require.True(t, ok)
	assert.Equal(t, auth.Identity{TenantID: "gamma", AgentID: "gamma"}, id)

	rotated := tenants()
	rotated["gamma"] = config.Tenant{Name: "gamma", Keys: []string{"gamma-new"}}
	require.NoError(t, a.Replace(rotated))

	_, ok = a.Identity("gamma-key")
	assert.False(t, ok)
	id, ok = a.Identity("gamma-new")
	require.True(t, ok)
	assert.Equal(t, "gamma", id.AgentID)
	assert.Equal(t, "gamma", id.TenantID)

	require.NoError(t, a.Replace(tenants()))
	_, ok = a.Identity("gamma-new")
	assert.False(t, ok)
	id, ok = a.Identity("acme-new")
	require.True(t, ok)
	assert.Equal(t, "acme", id.AgentID)
}

func TestReplaceKeepsPreviousIndexOnError(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	bad := tenants()
	bad["gamma"] = config.Tenant{Name: "gamma", Keys: []string{"beta-key"}}
	err = a.Replace(bad)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "beta-key")

	id, ok := a.Identity("beta-key")
	require.True(t, ok)
	assert.Equal(t, "beta", id.AgentID)
}

func TestNewRejectsSharedKeyWithoutRepeatingIt(t *testing.T) {
	ts := tenants()
	ts["gamma"] = config.Tenant{Name: "gamma", Keys: []string{"beta-key"}}

	_, err := auth.New(ts)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `tenant "gamma" shares a key with tenant "beta"`)
	assert.NotContains(t, err.Error(), "beta-key")
}

func TestIdentityOfUsesOrganisationAndCallerApp(t *testing.T) {
	id := auth.IdentityOf(config.Tenant{Name: "org-1", OrganisationID: "org-1", CallerAppID: "app-1"})
	assert.Equal(t, auth.Identity{TenantID: "org-1", AgentID: "app-1"}, id)

	env := auth.IdentityOf(config.Tenant{Name: "acme"})
	assert.Equal(t, auth.Identity{TenantID: "acme", AgentID: "acme"}, env)
}

func TestNewRejectsEmptyKey(t *testing.T) {
	_, err := auth.New(map[string]config.Tenant{"acme": {Name: "acme", Keys: []string{""}}})

	require.Error(t, err)
}

func TestPutHashedAndRemoveUpdateLookup(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	hash := auth.HashKey("gamma-key")
	require.NoError(t, a.PutHashed(config.Tenant{Name: "gamma"}, [][32]byte{hash}))

	tenant, ok := a.Lookup("gamma-key")
	require.True(t, ok)
	assert.Equal(t, "gamma", tenant.Name)

	a.Remove("gamma")
	_, ok = a.Lookup("gamma-key")
	assert.False(t, ok)

	_, ok = a.Lookup("acme-old")
	assert.True(t, ok, "removing one tenant leaves the others")
}

func TestPutHashedRejectsSharedHashWithoutRepeatingTheKey(t *testing.T) {
	a, err := auth.New(tenants())
	require.NoError(t, err)

	err = a.PutHashed(config.Tenant{Name: "gamma"}, [][32]byte{auth.HashKey("beta-key")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `tenant "gamma" shares a key with tenant "beta"`)
	assert.NotContains(t, err.Error(), "beta-key")
}
