package database

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const migrationBeforeEegLegal = 20261128120100
const eegLegalMigration = 20261130090000

// Migration 20261130090000 (platform#263): base.billing_masterdata gets eeg_legal (= base.eeg.legal) as its last
// column; all existing columns keep name, type and position (billing reads the view with m.*). Down restores the
// view as after the joining fee text.
func TestBillingMasterdataEegLegalMigrationUpDown(t *testing.T) {
	dbx, m := migrationDB(t, "eeg_legal_migration_test")
	require.NoError(t, m.Migrate(migrationBeforeEegLegal))
	before := viewColumns(t, dbx, "billing_masterdata")

	require.NoError(t, m.Migrate(eegLegalMigration))
	after := viewColumns(t, dbx, "billing_masterdata")
	require.Len(t, after, len(before)+1)
	assert.Equal(t, before, after[:len(before)], "existing columns unchanged, same order")
	assert.Equal(t, viewColumn{"eeg_legal", "text"}, after[len(after)-1], "new column at the end")

	for _, c := range []struct{ tenant, legal, participant string }{
		{"TE000061", "verein", "5f0c1a2e-0b7d-4c55-9a51-7d3f2b6a0061"},
		{"TE000062", "genossenschaft", "5f0c1a2e-0b7d-4c55-9a51-7d3f2b6a0062"},
		{"TE000063", "gesellschaft", "5f0c1a2e-0b7d-4c55-9a51-7d3f2b6a0063"},
		{"TE000064", "keine", "5f0c1a2e-0b7d-4c55-9a51-7d3f2b6a0064"},
	} {
		_, err := dbx.Exec(`INSERT INTO base.eeg (tenant, name, description, "rcNumber", area, legal, gridoperator_code,
			gridoperator_name, "communityId", street, "streetNumber", city, zip, email)
			VALUES ($1, 'EEG', 'Rechtsform-Test', $2, 'LOCAL', $3, 'AT009999', 'Test Operator', $4,
			'Weg', '1', 'Linz', '4020', 'legal@example.org')`,
			c.tenant, c.tenant, c.legal, "AT00999900000TC"+c.tenant[2:]+"000000000001")
		require.NoError(t, err)
		_, err = dbx.Exec(`INSERT INTO base.participant (id, tenant, firstname, lastname, "createdBy", "lastModifiedBy")
			VALUES ($1, $2, 'Erika', 'Mitglied', 'test', 'test')`, c.participant, c.tenant)
		require.NoError(t, err)
		var legal string
		require.NoError(t, dbx.Get(&legal, `SELECT eeg_legal FROM base.billing_masterdata WHERE tenant_id = $1`, c.tenant))
		assert.Equal(t, c.legal, legal, c.tenant)
	}

	require.NoError(t, m.Migrate(migrationBeforeEegLegal))
	assert.Equal(t, before, viewColumns(t, dbx, "billing_masterdata"), "down: view as after the joining fee text")

	require.NoError(t, m.Migrate(eegLegalMigration))
	assert.Equal(t, after, viewColumns(t, dbx, "billing_masterdata"), "up again")
}
