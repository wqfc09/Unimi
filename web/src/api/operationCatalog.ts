import { useQuery } from "@tanstack/react-query";
import { read } from "./client";
import { operationDefinitions } from "./operations";

export function useOperationCatalog(query: string, enabled = true) {
  const term = query.trim();
  return useQuery({
    queryKey: ["op", "tools.search", term],
    queryFn: async ({ signal }) => operationDefinitions(await read<unknown>("tools.search", { query: term }, signal)),
    enabled,
    staleTime: 30_000,
  });
}
