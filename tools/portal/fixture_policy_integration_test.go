package portal_test

import (
	"context"
	"testing"
)

func TestPortalFixtureBackgroundPoliciesCannotRaceSchemaTeardown(t *testing.T) {
	f := newPortalFixture(t)
	// Production migrations still install the real policies. The disposable
	// fixture must unschedule autonomous jobs before tests begin dropping schemas;
	// running those jobs is neither a portal-worker nor a retention assertion.
	var scheduled int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM timescaledb_information.jobs WHERE scheduled AND (hypertable_schema='portal_http' OR config->>'mat_hypertable_id' IN (SELECT id::text FROM _timescaledb_catalog.hypertable WHERE schema_name='portal_http'))`).Scan(&scheduled); err != nil {
		t.Fatal(err)
	}
	if scheduled != 0 {
		t.Fatalf("fixture has %d autonomous Timescale policies able to race schema teardown", scheduled)
	}
}
