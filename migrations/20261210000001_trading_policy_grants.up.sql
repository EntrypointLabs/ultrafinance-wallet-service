-- =============================================================================
-- Trading policy grants
-- Lets the runtime role read a business's trading policy, which vendoring owns.
-- Needs vendoring's 20261210000000_trading_policies first.
-- =============================================================================

grant select on app_trading_policy to uf_app;
