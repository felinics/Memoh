import type { Client } from "@connectrpc/connect";
import type { TenantService } from "./gen/memoh/iam/v1/tenant_pb.js";

type InvitationClient = Pick<Client<typeof TenantService>, "resendTenantInvitation">;

/** Send an existing pending invitation again, preserving its delivery mode and call options. */
export function repeatTenantInvitation(
  client: InvitationClient,
  ...args: Parameters<InvitationClient["resendTenantInvitation"]>
) {
  return client.resendTenantInvitation(...args);
}
