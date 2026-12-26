import { ApiError } from "@/lib/api";

export function topologyErrorCopy(error: unknown) {
  return error instanceof ApiError && [401, 403].includes(error.status)
    ? "Your role does not allow the service map. Ask an admin for access."
    : "Service topology couldn't be loaded.";
}