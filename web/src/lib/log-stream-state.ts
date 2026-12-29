export function mergeLogPages<T extends { id: string | number }>(pages: T[][], incoming: T): T[][] {
    if (pages.some(page => page.some(entry => entry.id === incoming.id))) {
        return pages.map(page => page.map(entry => entry.id === incoming.id ? incoming : entry));
    }
    return [[incoming, ...(pages[0] ?? [])].slice(0, 500), ...pages.slice(1)];
}

export function mergeLiveRequest<T extends { trace_id: string; state: string; instance_id?: string; sequence?: number }>(entries: T[], incoming: T): T[] {
    const previous = entries.find(entry => entry.trace_id === incoming.trace_id);
    if (previous && previous.instance_id === incoming.instance_id) {
        if ((incoming.sequence ?? 0) < (previous.sequence ?? 0)) return entries;
        const terminal = (state: string) => ['completed', 'recorded', 'unavailable'].includes(state);
        if (terminal(previous.state) && !terminal(incoming.state)) return entries;
    }
    // A reconnect can move the same trace to a new server instance. The first
    // event from that instance is authoritative, so remove the stale instance
    // instead of rendering two live rows for one request.
    const remaining = entries.filter(entry => entry.trace_id !== incoming.trace_id);
    return [incoming, ...remaining].slice(0, 256);
}

export function visibleLiveRequests<T>(entries: T[], connected: boolean): T[] {
    return connected ? entries : [];
}

export async function withIdleDeadline<T>(
    operation: Promise<T>,
    timeoutMs: number,
    onTimeout: () => void,
): Promise<T> {
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
        return await Promise.race([
            operation,
            new Promise<never>((_, reject) => {
                timer = setTimeout(() => {
                    const timeoutError = new Error(`Log stream heartbeat timed out after ${timeoutMs}ms`);
                    // Settle the race as a heartbeat timeout before aborting the
                    // underlying read. Otherwise its AbortError can win and the
                    // hook wrongly treats the timeout like an intentional unmount.
                    reject(timeoutError);
                    onTimeout();
                }, timeoutMs);
            }),
        ]);
    } finally {
        if (timer !== undefined) clearTimeout(timer);
    }
}

// Refresh the server's newest window without refetching loaded history. Entries
// that no longer match a filter inside that window must disappear as well.
export function mergeLogHead<T extends { id: string | number; time: number }>(pages: T[][], incoming: T[], previousIds = new Set(pages.flat().map(entry => entry.id))): T[][] {
    if (incoming.length === 0) return pages.map(page => page.filter(entry => !previousIds.has(entry.id)));
    const cutoff = Math.min(...incoming.map(entry => entry.time));
    const ids = new Set(incoming.map(entry => entry.id));
    const history = pages.map(page => page.filter(entry => !ids.has(entry.id) && (!previousIds.has(entry.id) || entry.time <= cutoff)));
    return [[...incoming, ...(history[0] ?? [])].slice(0, 500), ...history.slice(1)];
}
