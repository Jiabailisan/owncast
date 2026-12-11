import { WHEPIceServer } from '../../../interfaces/whep.model';

// TURN servers configured with a shared secret are handed out with credentials
// that expire a few minutes after /api/config was fetched. The viewer page loads
// the config once, so a connection made later (pressing play after a while, an
// automatic reconnect, a quality switch) would offer the relay expired
// credentials and fail for viewers that need it. Servers that carry credentials
// are therefore re-read right before each connection; plain STUN servers need no
// refresh.
export function hasIceCredentials(servers?: WHEPIceServer[]): boolean {
  return (servers || []).some(server => Boolean(server.username || server.credential));
}

export async function freshIceServers(
  current: WHEPIceServer[] | undefined,
  load: () => Promise<WHEPIceServer[] | undefined>,
): Promise<WHEPIceServer[] | undefined> {
  if (!hasIceCredentials(current)) {
    return current;
  }
  try {
    const fresh = await load();
    return fresh && fresh.length > 0 ? fresh : current;
  } catch {
    // Keep the credentials we have: they may still be valid, and a STUN-only
    // path can work without the relay.
    return current;
  }
}
