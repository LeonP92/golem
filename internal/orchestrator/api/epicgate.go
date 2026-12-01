package api

const epicWorkerGate = "(epic_id IS NULL OR EXISTS (SELECT 1 FROM shems WHERE shems.id = ? AND shems.supports_epics))"

// Decision: epicGatePool (available, claim): the run is running on the
// child's revision and every hard predecessor is integrated. epicGateResume:
// the run is still running on that revision. SQL, not Go, so ClaimTicket's
// conditional UPDATE stays atomic.
const (
	epicGatePool = "(epic_id IS NULL OR (epic_ready AND epic_id IN " +
		"(SELECT id FROM epics WHERE state = 'running' AND epics.approved_revision = tickets.epic_plan_revision)))"
	epicGateResume = "(epic_id IS NULL OR epic_id IN " +
		"(SELECT id FROM epics WHERE state = 'running' AND epics.approved_revision = tickets.epic_plan_revision))"
)
