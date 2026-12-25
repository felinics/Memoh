import {
  AccountService,
  AgentObservationService,
  AuthService,
  CredentialService,
  NotificationService,
  SiteService,
  TenantService,
  createClient,
} from '@memoh/api-sdk';
import { portalTransport } from './transport';

export const siteClient = createClient(SiteService, portalTransport);
export const authClient = createClient(AuthService, portalTransport);
export const accountClient = createClient(AccountService, portalTransport);
export const tenantClient = createClient(TenantService, portalTransport);
export const credentialClient = createClient(CredentialService, portalTransport);
export const notificationClient = createClient(NotificationService, portalTransport);
export const observationClient = createClient(AgentObservationService, portalTransport);
