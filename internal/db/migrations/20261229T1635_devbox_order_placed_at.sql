-- Leave earlier orders undated. A robot_ready event may come from a later resume.
ALTER TABLE public.devbox_instances ADD COLUMN order_placed_at timestamptz;

COMMENT ON COLUMN public.devbox_instances.order_placed_at IS
    'When the provider order was first recorded. Resuming provisioning keeps this time.';
