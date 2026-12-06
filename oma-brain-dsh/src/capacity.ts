import { CapacityExhaustedError } from "./claim.ts";

export const IDLE_RETIREMENT_MS = 60_000;

export interface CapacityMember {
  readonly id: string;
  readonly busy: boolean;
  readonly lastIdle: number;
  readonly initializing?: boolean;
  readonly awaitingInboundUntil?: number;
}

export function idleCandidate(member: CapacityMember, now = Date.now()): boolean {
  return !member.busy && !member.initializing && (member.awaitingInboundUntil ?? 0) <= now;
}

export function idleExpired(member: CapacityMember, now: number): boolean {
  return idleCandidate(member, now) && now - member.lastIdle > IDLE_RETIREMENT_MS;
}

export class SessionCapacity<T extends CapacityMember> {
  private reserved = 0;

  constructor(
    private readonly maxSessions: number,
    private readonly sessions: ReadonlyMap<string, T>,
    private readonly retiring: ReadonlyMap<string, unknown>,
    private readonly evict: (session: T) => void,
    private readonly maxActiveSessions: number = maxSessions,
  ) {}

  private activeLimit(): number {
    return Math.min(this.maxSessions, this.maxActiveSessions);
  }

  private residentLimit(): number {
    return Math.min(this.maxSessions, this.maxActiveSessions * 2);
  }

  private occupied(): number {
    const now = Date.now();
    let count = 0;
    for (const session of this.sessions.values()) {
      if (session.busy || session.initializing || (session.awaitingInboundUntil ?? 0) > now) count++;
    }
    return count;
  }

  available(): number {
    return Math.max(0, this.activeLimit() - this.occupied() - this.reserved);
  }

  reserve(): () => void {
    this.reserved++;
    try {
      if (this.occupied() + this.reserved > this.activeLimit()) {
        throw new CapacityExhaustedError();
      }
      while (this.sessions.size - this.retiring.size + this.reserved > this.residentLimit()) {
        const idle = [...this.sessions.values()]
          .filter((session) => idleCandidate(session) && !this.retiring.has(session.id))
          .sort((a, b) => a.lastIdle - b.lastIdle)[0];
        if (!idle) throw new CapacityExhaustedError();
        this.evict(idle);
      }
    } catch (error) {
      this.reserved--;
      throw error;
    }
    let held = true;
    return () => {
      if (held) this.reserved--;
      held = false;
    };
  }
}
