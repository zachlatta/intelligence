package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const attributionMigration = "20261228T0932_gateway_requests_bot_turn_from_token.sql"

// A gateway released before bot attribution writes gateway_requests with no bot columns, though its
// credential_id names the token it verified. The migration gives those rows the turn their token
// belongs to, and the trigger does the same for what such a gateway writes afterwards, so
// bot_llm_usage fills whichever gateway runs. Rows of a host-scoped token or a run stay unattributed.
func TestGatewayRequestsTakeTheirBotTurnFromTheirToken(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, attributionMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	row := func(q string, args ...any) (id string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return id
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader')
		ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	bot := row(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, 'bot-alpha', 'Bot Alpha', 'claude', 'm', 'claude', 'm', 'paseo') RETURNING id::text`)
	thread := row(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, bot)
	routine := row(`INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron)
		VALUES (1, $1, 'Digest', 'Summarize', '0 9 * * *') RETURNING id::text`, bot)
	chat := row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'message', 'running', 'host-1', 'paseo', now()) RETURNING id::text`, bot, thread)
	digest := row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, routine_id, status, host, runtime, started_at)
		VALUES (1, $1, $2, 'routine', $3, 'running', 'host-1', 'container', now()) RETURNING id::text`, bot, thread, routine)
	root := row(`INSERT INTO run_credentials (account_id, bot_turn_id, host, container_id, generation, token_hash, scopes, idle_timeout, hard_expires_at)
		VALUES (1, $1, 'host-1', 'ib-1-g0', 0, sha256('r'), '{}', interval '1 hour', now() + interval '1 day') RETURNING id::text`, digest)
	token := func(hash, turn, root string) string {
		return row(`INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, expires_at, bot_turn_id, run_credential_id)
			VALUES (1, 'gateway', 'host-1', sha256($1::text::bytea), 'exec_env', now() + interval '1 day', nullif($2, '')::uuid, nullif($3, '')::uuid) RETURNING id::text`, hash, turn, root)
	}
	chatTok, rootTok, hostTok := token("a", chat, ""), token("b", "", root), token("c", "", "")
	// what a gateway with no bot columns writes
	old := func(cred string) string {
		return row(`INSERT INTO gateway_requests (account_id, credential_id, host, provider, model, path, status, started_at, input_tokens, output_tokens)
			VALUES (1, nullif($1, '')::uuid, 'host-1', 'claude', 'm', '/v1/messages', 200, now(), 100, 10) RETURNING id::text`, cred)
	}
	type want struct{ bot, turn, routine string }
	wants := map[string]want{}
	write := func() {
		wants[old(chatTok)] = want{bot, chat, ""}
		wants[old(rootTok)] = want{bot, digest, routine}
		wants[old(hostTok)] = want{}
		wants[old("")] = want{}
	}
	write()
	// Two bots answering in one topic shared a lane, and with it one relay route: once the second had a
	// turn there, a request's token may be the other's. Those rows stay unattributed; the first bot's
	// from before then do not.
	beta := row(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES (1, 'bot-beta', 'Bot Beta', 'claude', 'm', 'claude', 'm', 'paseo') RETURNING id::text`)
	betaThread := row(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, beta)
	shared := func(bot, thread, ago string) string {
		return row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, host, runtime, own_folder, started_at)
			VALUES (1, $1, $2, '99999999-2222-4333-8444-555555555555', 'comms', 'running', 'host-1', 'paseo', true, now() - $3::text::interval) RETURNING id::text`, bot, thread, ago)
	}
	first, second := shared(bot, thread, "10 minutes"), shared(beta, betaThread, "5 minutes")
	firstTok, secondTok := token("d", first, ""), token("e", second, "")
	at := func(cred, ago string) string {
		id := old(cred)
		if _, err := d.Owner.Exec(ctx, `UPDATE gateway_requests SET started_at = now() - $2::text::interval WHERE id = $1::bigint`, id, ago); err != nil {
			t.Fatal(err)
		}
		return id
	}
	wants[at(firstTok, "7 minutes")] = want{bot, first, ""}
	wants[at(firstTok, "3 minutes")] = want{}
	wants[at(secondTok, "3 minutes")] = want{}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	write()
	for id, w := range wants {
		var got want
		if err := d.Owner.QueryRow(ctx, `SELECT coalesce(bot_id::text, ''), coalesce(bot_turn_id::text, ''), coalesce(routine_id::text, '')
			FROM gateway_requests WHERE id = $1::bigint`, id).Scan(&got.bot, &got.turn, &got.routine); err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("request %s = %+v, want %+v", id, got, w)
		}
	}
	for turn, kind := range map[string]string{chat: "message", digest: "routine"} {
		var gotKind string
		var n, in int64
		if err := d.Owner.QueryRow(ctx, `SELECT turn_kind, requests, input_tokens FROM bot_llm_usage WHERE bot_turn_id = $1`, turn).Scan(&gotKind, &n, &in); err != nil {
			t.Fatalf("bot_llm_usage of the %s turn: %v", kind, err)
		}
		if gotKind != kind || n != 2 || in != 200 {
			t.Errorf("bot_llm_usage of the %s turn: kind %s, %d requests, %d input tokens; want 2 and 200", kind, gotKind, n, in)
		}
	}
}
