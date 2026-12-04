-- The agent API gateway caches each broker login's access token in memory, opened from its sealed
-- row, and never refreshes one itself: the broker does. So every change to a login (a refresh, a
-- new enrollment, enabling, disabling, a status change or removal) sends
-- NOTIFY broker_login_refreshed with the login's id, and the gateway drops what it cached. The
-- payload is an id, never a token.

CREATE FUNCTION broker_login_refreshed_notify() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('broker_login_refreshed', OLD.id::text);
        RETURN OLD;
    END IF;
    PERFORM pg_notify('broker_login_refreshed', NEW.id::text);
    RETURN NEW;
END
$$;

CREATE TRIGGER broker_login_refreshed
    AFTER INSERT OR UPDATE OR DELETE ON broker_provider_logins
    FOR EACH ROW EXECUTE FUNCTION broker_login_refreshed_notify();
