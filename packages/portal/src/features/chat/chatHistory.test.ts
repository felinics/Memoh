import { InfiniteQueryObserver, QueryClient } from '@tanstack/react-query';
import { describe, expect, it } from 'vitest';
import {
  chatConversationsKey,
  chatSubagentsKey,
  chatSubagentsPrefix,
  directoryHead,
  invalidateConversationDirectory,
  invalidateSubagentDirectory,
} from './chatHistory';

const principal = { tenantId: 'tenant-a', userId: 'user-1' };
const otherUser = { tenantId: 'tenant-a', userId: 'user-2' };
const otherTenant = { tenantId: 'tenant-b', userId: 'user-1' };

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

function seedDirectory(client: QueryClient, key: readonly unknown[]) {
  client.setQueryData(key, { pages: [{ items: [], nextPageToken: 'p2', refresh: 0 }], pageParams: [''] });
}

describe('subagent directory cache invalidation', () => {
  it('shares member-scoped prefix across archived and non-archived child keys', () => {
    const prefix = chatSubagentsPrefix(principal);
    const active = chatSubagentsKey(principal, 'parent-1');
    const archived = chatSubagentsKey(principal, 'parent-1', true);
    expect(active.slice(0, prefix.length)).toEqual(prefix);
    expect(archived.slice(0, prefix.length)).toEqual(prefix);
    expect(active).not.toEqual(archived);
    expect(chatSubagentsPrefix(otherUser)).not.toEqual(prefix);
    expect(chatSubagentsPrefix(otherTenant)).not.toEqual(prefix);
  });

  it('invalidates only the target parent across default and archived filters', () => {
    const client = new QueryClient();
    const p1 = chatSubagentsKey(principal, 'parent-1');
    const p1Archived = chatSubagentsKey(principal, 'parent-1', true);
    const p2 = chatSubagentsKey(principal, 'parent-2');
    const otherUserP1 = chatSubagentsKey(otherUser, 'parent-1');
    const otherTenantP1 = chatSubagentsKey(otherTenant, 'parent-1');
    for (const key of [p1, p1Archived, p2, otherUserP1, otherTenantP1]) {
      seedDirectory(client, key);
    }

    invalidateSubagentDirectory(client, principal, 'parent-1');

    expect(client.getQueryState(p1)?.isInvalidated).toBe(true);
    expect(client.getQueryState(p1Archived)?.isInvalidated).toBe(true);
    expect(client.getQueryState(p2)?.isInvalidated).toBe(false);
    expect(client.getQueryState(otherUserP1)?.isInvalidated).toBe(false);
    expect(client.getQueryState(otherTenantP1)?.isInvalidated).toBe(false);
  });

  it('invalidates only current member subagent prefix when parent is omitted or root directory refreshes', () => {
    const client = new QueryClient();
    const root = chatConversationsKey(principal);
    const p1 = chatSubagentsKey(principal, 'parent-1');
    const p2 = chatSubagentsKey(principal, 'parent-2', true);
    const otherUserP1 = chatSubagentsKey(otherUser, 'parent-1');
    const otherTenantP1 = chatSubagentsKey(otherTenant, 'parent-1');
    for (const key of [root, p1, p2, otherUserP1, otherTenantP1]) {
      seedDirectory(client, key);
    }

    invalidateSubagentDirectory(client, principal);

    expect(client.getQueryState(p1)?.isInvalidated).toBe(true);
    expect(client.getQueryState(p2)?.isInvalidated).toBe(true);
    expect(client.getQueryState(root)?.isInvalidated).toBe(false);
    expect(client.getQueryState(otherUserP1)?.isInvalidated).toBe(false);
    expect(client.getQueryState(otherTenantP1)?.isInvalidated).toBe(false);

    client.setQueryData(p1, { pages: [{ items: [], nextPageToken: 'p2', refresh: 0 }], pageParams: [''] });
    invalidateConversationDirectory(client, principal);

    expect(client.getQueryState(root)?.isInvalidated).toBe(true);
    expect(client.getQueryState(p1)?.isInvalidated).toBe(true);
    expect(client.getQueryState(otherUserP1)?.isInvalidated).toBe(false);
    expect(client.getQueryState(otherTenantP1)?.isInvalidated).toBe(false);
  });

  it('defers invalidation received during forward pagination without dropping appended page', async () => {
    const client = new QueryClient();
    const queryKey = chatSubagentsKey(principal, 'parent-1');
    const page2 = deferred<{ items: string[]; nextPageToken: string; refresh: number }>();

    const observer = new InfiniteQueryObserver(client, {
      queryKey,
      initialPageParam: '',
      queryFn: async ({ pageParam }) => {
        if (!pageParam) return { items: ['c1'], nextPageToken: 'tok-2', refresh: 0 };
        return page2.promise;
      },
      getNextPageParam: (last) => last.nextPageToken || undefined,
    });
    const unsubscribe = observer.subscribe(() => {});
    try {
      await observer.refetch();
      const appending = observer.fetchNextPage();
      await Promise.resolve();

      invalidateSubagentDirectory(client, principal, 'parent-1');
      expect(directoryHead(client, queryKey).pending).toBe(true);

      page2.resolve({ items: ['c2'], nextPageToken: '', refresh: 0 });
      await appending;

      const data = client.getQueryData<{ pages: { items: string[] }[] }>(queryKey);
      expect(data?.pages.flatMap((page) => page.items)).toEqual(['c1', 'c2']);
      expect(directoryHead(client, queryKey).pending).toBe(true);
    } finally {
      unsubscribe();
    }
  });
});
