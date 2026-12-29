-- The same bigrams, found faster. Every insert of a message, and every update that gives it its turn,
-- computes them for the index: that was nearly all the time a long message took to save. The old body
-- looked for whitespace in every pair, and sorted them all by the database's locale before it dropped the
-- repeated ones. This one hashes the pairs by their bytes, which is what makes two of them different, and
-- looks for whitespace only in the distinct ones: a third of the time.
-- Postgres cannot know how long the text is when it plans this, and would sort: hence enable_sort.
-- The results are the same, so the index stays as it is.
CREATE OR REPLACE FUNCTION bot_message_bigrams(s text) RETURNS text[]
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET enable_sort = off AS $$
    SELECT ARRAY(
        SELECT pair FROM (
            SELECT DISTINCT (ch || lead(ch) OVER (ORDER BY ord)) COLLATE "C" AS pair
            FROM string_to_table(lower(s), NULL) WITH ORDINALITY AS u(ch, ord)
        ) pairs
        WHERE pair COLLATE "default" !~ '\s'
    );
$$;
