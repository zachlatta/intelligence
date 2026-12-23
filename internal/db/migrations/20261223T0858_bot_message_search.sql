-- Fast case-insensitive substring search across all of an account's bot messages (every thread,
-- archived bots included), with between-bots talk separated so owner conversations rank first.
--
-- bot_message_search is the single SQL definition of between_bots used by both the chat stream
-- (readBotMessages) and message search (search_bot_messages).
--
-- Postgres does not mark texticlike (ILIKE) leakproof, so an RLS policy on bot_messages stops the
-- planner from pushing ILIKE into a GIN index directly. search_bot_messages() enforces the exact
-- same account boundary via current_account_id() (which reads session_user) as SECURITY DEFINER so
-- the planner can use bot_messages_account_body_trgm (3+ char terms) and
-- bot_messages_account_bigrams (2-char Unicode terms) while keeping strict per-account isolation.

CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS btree_gin;

CREATE FUNCTION bot_message_bigrams(s text) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT COALESCE(ARRAY(
        SELECT DISTINCT ch || next_ch
        FROM (
            SELECT ch, lead(ch) OVER (ORDER BY ord) AS next_ch
            FROM unnest(string_to_array(lower(s), NULL)) WITH ORDINALITY AS u(ch, ord)
        ) pairs
        WHERE next_ch IS NOT NULL
          AND ch !~ '\s'
          AND next_ch !~ '\s'
    ), ARRAY[]::text[]);
$$;

COMMENT ON FUNCTION bot_message_bigrams(text) IS 'Distinct lowercase non-whitespace 2-character substrings (Unicode-safe) indexed by bot_messages_account_bigrams for fast 2-character search';

CREATE INDEX bot_messages_account_body_trgm ON bot_messages USING gin (account_id, body gin_trgm_ops);
CREATE INDEX bot_messages_account_bigrams ON bot_messages USING gin (account_id, bot_message_bigrams(body));

CREATE VIEW bot_message_search WITH (security_invoker = true) AS
SELECT m.id,
       m.account_id,
       m.bot_id,
       m.thread_id,
       m.role,
       m.body,
       m.created_at,
       CASE m.role
           WHEN 'user' THEN m.origin_class <> 'owner'
           WHEN 'bot' THEN t.kind = 'message' AND NOT t.asked_owner AND t.notify_count = 0
               AND (t.trigger_message_id IS NOT NULL OR t.retry_of_turn_id IS NOT NULL)
               AND NOT EXISTS (SELECT 1 FROM bot_messages u WHERE u.id = t.trigger_message_id AND u.role = 'user' AND u.origin_class = 'owner')
               AND NOT EXISTS (SELECT 1 FROM bot_messages u WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner')
               AND NOT EXISTS (SELECT 1 FROM bot_turns r JOIN bot_messages u ON u.turn_id = r.id AND u.role = 'user' AND u.origin_class = 'owner' WHERE r.retry_of_turn_id = t.id)
           ELSE false
       END IS TRUE AS between_bots
FROM bot_messages m
LEFT JOIN bot_turns t ON t.id = m.turn_id;

COMMENT ON VIEW bot_message_search IS 'Every message in bots'' threads with between_bots (the single rule for talk between bots or agents with no owner involvement, shared by the chat stream and search_bot_messages)';

CREATE FUNCTION bot_message_probe_ids(p_acct bigint, p_conds text) RETURNS bigint[]
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path = public, pg_temp SET enable_seqscan = off AS $$
DECLARE
    v_ids bigint[];
BEGIN
    EXECUTE format('SELECT ARRAY(SELECT m.id FROM bot_messages m WHERE m.account_id = $1 %s LIMIT 15001)', p_conds)
        INTO v_ids USING p_acct;
    RETURN v_ids;
END;
$$;

REVOKE ALL ON FUNCTION bot_message_probe_ids(bigint, text) FROM PUBLIC;

COMMENT ON FUNCTION bot_message_probe_ids(bigint, text) IS 'Internal helper for search_bot_messages: probes up to 15001 matching message IDs using GIN trigram/bigram indexes';

CREATE FUNCTION search_bot_messages(query text, lim int DEFAULT 50, off int DEFAULT 0)
RETURNS TABLE (
    id bigint,
    bot_id text,
    bot_slug text,
    bot_name text,
    archived boolean,
    thread_id text,
    is_default_thread boolean,
    role text,
    from_owner boolean,
    sender text,
    snippet text,
    created_at timestamptz,
    between_bots boolean
)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
DECLARE
    v_acct bigint;
    v_trimmed text;
    v_terms text[];
    v_has_trgm boolean := false;
    v_bigrams text[] := ARRAY[]::text[];
    v_gin_conds text := '';
    v_ilike_conds text := '';
    v_term text;
    v_pat text;
    v_first text;
    v_lim int;
    v_off int;
    v_cap int;
    v_ids bigint[];
    v_direct_ids bigint[];
    v_direct_total int;
    v_page_ids bigint[];
    v_need int;
    v_bb_off int;
    v_bb_ids bigint[];
BEGIN
    v_acct := current_account_id();
    IF v_acct IS NULL THEN
        RETURN;
    END IF;
    v_trimmed := btrim(coalesce(query, ''));
    IF char_length(v_trimmed) < 2 THEN
        RETURN;
    END IF;
    v_terms := regexp_split_to_array(v_trimmed, '\s+');
    IF v_terms IS NULL OR array_length(v_terms, 1) IS NULL THEN
        RETURN;
    END IF;
    IF array_length(v_terms, 1) > 8 THEN
        v_terms := v_terms[1:8];
    END IF;
    v_lim := greatest(1, least(coalesce(lim, 50), 200));
    v_off := greatest(0, least(coalesce(off, 0), 5000));
    v_cap := v_off + v_lim;

    FOREACH v_term IN ARRAY v_terms LOOP
        v_pat := '%' || replace(replace(replace(v_term, '\', '\\'), '%', '\%'), '_', '\_') || '%';
        v_ilike_conds := v_ilike_conds || format(' AND m.body ILIKE %L ESCAPE ''\''', v_pat);
        IF char_length(v_term) >= 3 THEN
            v_has_trgm := true;
        ELSIF char_length(v_term) = 2 THEN
            v_bigrams := array_append(v_bigrams, lower(v_term));
        END IF;
    END LOOP;
    v_first := lower(v_terms[1]);

    -- Probe up to 15,001 matching message IDs via GIN indexes without joining bot_turns.
    -- Never combine gin_trgm_ops (lossy/recheck) and bot_messages_account_bigrams in one BitmapAnd,
    -- which would force Postgres to recompute bot_message_bigrams(m.body) on every candidate row.
    IF array_length(v_bigrams, 1) IS NOT NULL THEN
        IF NOT v_has_trgm THEN
            -- Pure 2-char query: exact bigram GIN scan + ILIKE filter (no gin_trgm_ops involved).
            v_gin_conds := format(' AND bot_message_bigrams(m.body) @> %L::text[]', v_bigrams) || v_ilike_conds;
            v_ids := bot_message_probe_ids(v_acct, v_gin_conds);
        ELSE
            -- Mixed 2-char + 3+-char query: probe exact bigram index alone first.
            v_ids := bot_message_probe_ids(v_acct, format(' AND bot_message_bigrams(m.body) @> %L::text[]', v_bigrams));
            IF v_ids IS NULL OR array_length(v_ids, 1) IS NULL THEN
                RETURN;
            END IF;
            IF array_length(v_ids, 1) <= 15000 THEN
                -- Complete set of rows matching the 2-char term(s); filter by all ILIKE terms.
                EXECUTE format(
                    'SELECT ARRAY(SELECT m.id FROM bot_messages m WHERE m.id = ANY($1) AND m.account_id = $2 %s)',
                    v_ilike_conds
                ) INTO v_ids USING v_ids, v_acct;
            ELSE
                -- 2-char term is very common (> 15,000 hits); probe via trigram index instead.
                v_ids := bot_message_probe_ids(v_acct, v_ilike_conds);
            END IF;
        END IF;
    ELSE
        -- 3+-char terms only: probe via trigram GIN index.
        v_ids := bot_message_probe_ids(v_acct, v_ilike_conds);
    END IF;

    IF v_ids IS NULL OR array_length(v_ids, 1) IS NULL THEN
        RETURN;
    END IF;

    IF array_length(v_ids, 1) <= 15000 THEN
        -- Selective / mid-frequency path: sort the matched IDs newest-first once, take direct hits
        -- up to v_cap, and only scan between-bots hits if direct hits did not fill the requested page.
        SELECT ARRAY(
            SELECT s.id
            FROM (
                SELECT m.id, m.created_at
                FROM bot_messages m
                WHERE m.id = ANY(v_ids) AND m.account_id = v_acct
                ORDER BY m.created_at DESC, m.id DESC
            ) ord
            JOIN bot_message_search s ON s.id = ord.id
            WHERE NOT s.between_bots
            ORDER BY ord.created_at DESC, ord.id DESC
            LIMIT v_cap
        ) INTO v_direct_ids;

        v_direct_total := coalesce(array_length(v_direct_ids, 1), 0);
        IF v_direct_total > v_off THEN
            v_page_ids := v_direct_ids[(v_off + 1):least(v_direct_total, v_cap)];
        ELSE
            v_page_ids := ARRAY[]::bigint[];
        END IF;

        v_need := v_lim - coalesce(array_length(v_page_ids, 1), 0);
        IF v_need > 0 THEN
            -- Direct hits did not fill the page (so v_direct_total < v_cap is the exact count of direct hits).
            v_bb_off := greatest(0, v_off - v_direct_total);
            SELECT ARRAY(
                SELECT s.id
                FROM (
                    SELECT m.id, m.created_at
                    FROM bot_messages m
                    WHERE m.id = ANY(v_ids) AND m.account_id = v_acct
                    ORDER BY m.created_at DESC, m.id DESC
                ) ord
                JOIN bot_message_search s ON s.id = ord.id
                WHERE s.between_bots
                ORDER BY ord.created_at DESC, ord.id DESC
                OFFSET v_bb_off LIMIT v_need
            ) INTO v_bb_ids;
            v_page_ids := v_page_ids || coalesce(v_bb_ids, ARRAY[]::bigint[]);
        END IF;
    ELSE
        -- High-frequency path (> 15,000 matches): scan newest-first via bot_messages_account using
        -- ILIKE only (never recomputing bigrams per row), and skip between-bots when direct fills the page.
        EXECUTE format($q$
            SELECT ARRAY(
                SELECT m.id
                FROM bot_message_search m
                WHERE m.account_id = $1 %s AND NOT m.between_bots
                ORDER BY m.created_at DESC, m.id DESC
                LIMIT $2
            )
        $q$, v_ilike_conds) INTO v_direct_ids USING v_acct, v_cap;

        v_direct_total := coalesce(array_length(v_direct_ids, 1), 0);
        IF v_direct_total > v_off THEN
            v_page_ids := v_direct_ids[(v_off + 1):least(v_direct_total, v_cap)];
        ELSE
            v_page_ids := ARRAY[]::bigint[];
        END IF;

        v_need := v_lim - coalesce(array_length(v_page_ids, 1), 0);
        IF v_need > 0 THEN
            v_bb_off := greatest(0, v_off - v_direct_total);
            EXECUTE format($q$
                SELECT ARRAY(
                    SELECT m.id
                    FROM bot_message_search m
                    WHERE m.account_id = $1 %s AND m.between_bots
                    ORDER BY m.created_at DESC, m.id DESC
                    OFFSET $2 LIMIT $3
                )
            $q$, v_ilike_conds) INTO v_bb_ids USING v_acct, v_bb_off, v_need;
            v_page_ids := v_page_ids || coalesce(v_bb_ids, ARRAY[]::bigint[]);
        END IF;
    END IF;

    IF v_page_ids IS NULL OR array_length(v_page_ids, 1) IS NULL THEN
        RETURN;
    END IF;

    RETURN QUERY
    SELECT c.id, c.bot_id::text, b.slug, b.name, b.deleted_at IS NOT NULL,
           c.thread_id::text, th.is_default, c.role, s.from_owner, s.sender,
           CASE WHEN length(bm.body) <= 500 THEN bm.body
                ELSE substring(bm.body FROM greatest(1, position(v_first IN lower(bm.body)) - 160) FOR 480) END,
           c.created_at, c.between_bots
    FROM unnest(v_page_ids) WITH ORDINALITY AS p(id, ord)
    JOIN bot_message_search c ON c.id = p.id AND c.account_id = v_acct
    JOIN bot_messages bm ON bm.id = c.id AND bm.account_id = v_acct
    JOIN bots b ON b.id = c.bot_id AND b.account_id = v_acct
    JOIN bot_threads th ON th.id = c.thread_id AND th.account_id = v_acct
    JOIN bot_message_senders s ON s.message_id = c.id
    ORDER BY p.ord;
END;
$$;

COMMENT ON FUNCTION search_bot_messages(text, int, int) IS 'Search the signed-in account''s bot messages (2+ chars, Unicode-safe, all threads, archived bots included) case-insensitively by substring, owner conversations before between-bots talk, newest first, with offset pagination';
