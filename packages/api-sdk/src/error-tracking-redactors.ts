const clientPathRedactors = /* @__PURE__ */ new WeakMap<object, readonly RegExp[]>();

export function registerClientPathRedactors(
  client: object,
  pathRedactors: readonly RegExp[] | undefined,
): void {
  if (pathRedactors && pathRedactors.length > 0) {
    clientPathRedactors.set(client, [...pathRedactors]);
  } else {
    clientPathRedactors.delete(client);
  }
}

export function getClientPathRedactors(
  client: object | undefined,
): readonly RegExp[] | undefined {
  return client ? clientPathRedactors.get(client) : undefined;
}
