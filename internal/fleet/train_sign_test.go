package fleet

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestTrainCommandIsolation(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	const kind = hostclient.MergeQueueReleaseKind
	if _, err := r.Enqueue(t.Context(), "host-1", kind, nil, time.Minute, t1); err == nil {
		t.Fatal("public release enqueue")
	}
	if _, err := EnqueueTx(t.Context(), nil, "host-1", kind, nil, time.Minute, t1); err == nil {
		t.Fatal("generic release enqueue")
	}
	if _, err := EnqueueByTx(t.Context(), nil, "host-1", kind, nil, time.Minute, nil, t1); err == nil {
		t.Fatal("timed release enqueue")
	}
	for _, body := range []string{`{"train":{"commandId":"other"}}`, "invalid", `{"output":"untrusted"}`} {
		var id string
		if err := r.p.QueryRow(t.Context(), `INSERT INTO commands(host,kind,args,status,created_at,expires_at)
			VALUES('host-1',$1,'{}','sent',$2,$3) RETURNING id::text`, kind, t1, t1.Add(time.Hour)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		u := hostclient.CommandUpdate{ID: id, Result: []byte(body), Status: hostclient.CommandSucceeded, Error: "untrusted"}
		if err := r.UpdateCommand(t.Context(), "host-1", u, t1); err != nil {
			t.Fatal(err)
		}
		c, err := r.Command(t.Context(), id)
		if err != nil || c.Status != hostclient.CommandFailed || c.Error != "release_invalid" || len(c.Result) != 0 {
			t.Fatal("untrusted result persisted or not acknowledged", err)
		}
	}
}
