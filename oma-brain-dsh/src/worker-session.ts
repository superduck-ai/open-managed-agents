import { consumeInbound, SessionParkedError, type CcrClient, type CcrSession } from "./ccrv2/index.ts";
import type { TaskAdmissionStage } from "./claim.ts";

export async function openWorkerSession(
  session: CcrSession,
  client: CcrClient,
  watch: (task: Promise<void>) => void,
  retire: (session: CcrSession) => Promise<void>,
  stage: (stage: TaskAdmissionStage) => void,
  retireParked?: (session: CcrSession) => Promise<void>,
): Promise<void> {
  let inbound: Promise<void> | undefined;
  const startInbound = () => {
    if (inbound) return;
    inbound = consumeInbound(client, session).finally(() => retire(session));
    watch(inbound);
  };
  session.onRecoveryBlocked(startInbound);
  session.onRecoveryContinuation(watch);
  stage("open_session");
  try {
    await session.open();
  } catch (error) {
    if (error instanceof SessionParkedError) {
      await (retireParked ?? retire)(session);
      return;
    }
    throw error;
  }
  stage("start_inbound");
  startInbound();
}
