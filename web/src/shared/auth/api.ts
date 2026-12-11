import { consoleApi, type ConsoleRequestContext } from '../api/client';

export type AuthAccount = {
  effectiveOrganizationUuid?: string;
  default_organization_uuid?: string;
  permissions?: string[];
  uuid: string;
  tagged_id?: string;
  email_address: string;
  full_name?: string;
  display_name?: string;
  memberships?: AuthMembership[];
};

export type AuthMembership = {
  user_uuid?: string;
  user_id?: string;
  role?: string;
  seat_tier?: string;
  organization?: {
    uuid?: string;
    name?: string;
    settings?: {
      default_workspace_settings?: {
        enable_api_keys?: boolean;
      };
    };
  };
};

export type OrganizationAccess = {
  source: 'organization_member' | 'platform_admin';
  organization: { uuid: string; name: string };
  organization_role: string;
  workspace_role: string;
};

export type SessionExecutionRuntimes = {
  available: string[];
  default: string;
};

export type BootstrapResponse = {
  organization_access?: OrganizationAccess | null;
  platform_access?: PlatformAccess;
  session_execution_runtimes?: SessionExecutionRuntimes;
  account: AuthAccount | null;
  csrf_token?: string;
};

export type PlatformAccess = { role: string | null; permissions: string[] };

export type SendMagicLinkResponse = {
  sent: boolean;
  fallback_code_configuration: unknown | null;
  sso_url: string | null;
  magic_link_intent_available: boolean | null;
};

export type VerifyMagicLinkResponse = {
  success: boolean;
  created?: boolean;
  account?: AuthAccount;
};

export function fetchBootstrap(context: ConsoleRequestContext = {}) {
  return consoleApi<BootstrapResponse>('/api/bootstrap', { context });
}

export function sendMagicLink(emailAddress: string) {
  return consoleApi<SendMagicLinkResponse>('/api/auth/send_magic_link', {
    method: 'POST',
    body: JSON.stringify({ email_address: emailAddress }),
  });
}

export function verifyMagicLink(emailAddress: string, code: string) {
  return consoleApi<VerifyMagicLinkResponse>('/api/auth/verify_magic_link', {
    method: 'POST',
    body: JSON.stringify({
      credentials: {
        method: 'code',
        code,
        email_address: emailAddress,
      },
    }),
  });
}

export function logout() {
  return consoleApi<{ ok: boolean }>('/api/auth/logout', {
    method: 'POST',
  });
}
