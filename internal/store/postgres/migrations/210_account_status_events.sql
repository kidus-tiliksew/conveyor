-- The two account status kinds join every kind migration 176 admits. NOT VALID
-- keeps the retired kinds of historical rows, as migration 176 did.
ALTER TABLE deployment_events DROP CONSTRAINT deployment_events_kind_check;
ALTER TABLE deployment_events ADD CONSTRAINT deployment_events_kind_check CHECK (kind IN (
    'identity.legacy_token_rotated', 'identity.legacy_bindings_healed',
    'identity.personal_token_issued', 'identity.personal_token_revoked',
    'identity.signin_link_issued', 'identity.signin_link_redeemed',
    'identity.invitation_delivery_sent', 'identity.invitation_delivery_failed',
    'identity.invitation_delivery_fallback',
    'identity.dashboard_session_created', 'identity.dashboard_session_revoked',
    'identity.password_set', 'identity.password_changed', 'identity.display_name_changed',
    'identity.oauth_grant_created', 'identity.oauth_grant_revoked',
    'identity.oauth_refresh_reuse_detected',
    'identity.account_deactivated', 'identity.account_reactivated'
)) NOT VALID;
