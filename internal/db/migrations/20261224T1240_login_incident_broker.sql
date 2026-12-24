-- resolved_by = 'broker': the host leases the login from the subscription broker, whose own copy
-- works, so what failed was the host's old copy of the token: Intelligence repairs that itself, and
-- there is nothing to sign in to. A server from before this reads such a row as any resolved one.
ALTER TABLE login_incidents DROP CONSTRAINT login_incidents_resolved_by_check;
ALTER TABLE login_incidents ADD CONSTRAINT login_incidents_resolved_by_check
    CHECK (resolved_by IN ('', 'reading', 'manual', 'gateway', 'broker'));
