package boxwire

const (
	DisplayPath  = "/api/boxes/display"
	TicketHeader = "X-Box-Ticket"
	ReadHeader   = "X-Box-Read"
	ListQuery    = `SELECT b.id::text,b.generation,b.repo,b.branch,p.host,b.phase,p.queue_reason,
 b.last_activity_at,b.stopped_at,b.idle_warned_at,b.reminder_sent_at,b.snapshot_meta->>'manifest',
 ARRAY(SELECT t.id::text||' '||t.state FROM pod_terminals t WHERE t.pod_id=b.id AND t.generation=b.generation AND t.state<>'exited' ORDER BY t.attached_at),
 b.image,b.recovery_status FROM pods b JOIN pod_placements p ON p.pod_id=b.id
 WHERE b.owner_kind='personal' AND b.deleted_at IS NULL ORDER BY b.created_at DESC`
)

type Action struct {
	Generation                                int
	Request, Repo, Branch, Terminal, Manifest string
	Args                                      []string
}
type Ticket struct{ Token, Terminal string }
