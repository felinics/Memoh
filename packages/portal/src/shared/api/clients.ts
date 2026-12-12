import {
  AccountService,
  AuthService,
  CredentialService,
  NotificationService,
  SiteService,
  TeamService,
  createClient,
} from '@memoh/api-sdk';
import { portalTransport } from './transport';

export const siteClient = createClient(SiteService, portalTransport);
export const authClient = createClient(AuthService, portalTransport);
export const accountClient = createClient(AccountService, portalTransport);
export const teamClient = createClient(TeamService, portalTransport);
export const credentialClient = createClient(CredentialService, portalTransport);
export const notificationClient = createClient(NotificationService, portalTransport);
