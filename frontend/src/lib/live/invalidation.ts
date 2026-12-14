import type { LiveTopic, WsLiveEventPayload } from '../types';

export class InvalidationTracker {
	private seenIds = new Set<string>();
	private seenOrder: string[] = [];
	private revisions = new Map<string, number>();
	private readonly maxSeen: number;

	constructor(maxSeen = 4096) {
		this.maxSeen = maxSeen;
	}

	shouldAccept(ev: WsLiveEventPayload): boolean {
		if (this.seenIds.has(ev.event_id)) {
			return false;
		}
		this.seenIds.add(ev.event_id);
		this.seenOrder.push(ev.event_id);
		if (this.seenOrder.length > this.maxSeen) {
			const oldest = this.seenOrder.shift();
			if (oldest) this.seenIds.delete(oldest);
		}
		const key = `${ev.topic}:${ev.resource_id}`;
		const prevRev = this.revisions.get(key) ?? 0;
		if (ev.revision <= prevRev) {
			return false;
		}
		this.revisions.set(key, ev.revision);
		return true;
	}

	reset(): void {
		this.seenIds.clear();
		this.seenOrder = [];
		this.revisions.clear();
	}
}

export function allLiveTopics(): LiveTopic[] {
	return ['nodes', 'usage', 'billing'];
}
