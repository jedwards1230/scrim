/** The hub labels an agent "Device: NAME", "OAuth: CLIENT ID" or "Forwarded agent". */
export function agentName(agent: string): string {
  if (agent.startsWith("Device: ")) return agent.slice("Device: ".length);
  if (!agent.startsWith("OAuth: ")) return "An agent";
  const client = agent.slice("OAuth: ".length);
  // A client id can be the address of the client's metadata document.
  return client.startsWith("https://") && URL.canParse(client) ? new URL(client).hostname : client;
}
