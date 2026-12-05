globalThis.fetch = async input => {
  const url = new URL(String(input));
  if (url.hostname === "api.geckoterminal.com" && url.pathname.includes("/dexes/")) {
    // The journal records exactly which chain was requested even with no pools.
    return Response.json({ data: [] });
  }
  throw new Error("Unexpected external request in paper startup fixture");
};
