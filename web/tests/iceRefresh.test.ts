import { freshIceServers, hasIceCredentials } from '../components/video/webrtc/ice-refresh';

const stun = [{ urls: 'stun:stun.example.com:3478' }];
const turn = [
  { urls: 'turn:turn.example.com:3478', username: '1700000000:viewer', credential: 'old' },
];
const freshTurn = [
  { urls: 'turn:turn.example.com:3478', username: '1700000300:viewer', credential: 'new' },
];

describe('freshIceServers', () => {
  test('does not reload STUN-only configurations', async () => {
    const load = jest.fn();
    expect(hasIceCredentials(stun)).toBe(false);
    await expect(freshIceServers(stun, load)).resolves.toBe(stun);
    expect(load).not.toHaveBeenCalled();
  });

  test('replaces expiring TURN credentials with freshly issued ones', async () => {
    await expect(freshIceServers(turn, async () => freshTurn)).resolves.toBe(freshTurn);
  });

  test('keeps the current servers when the reload fails or returns nothing', async () => {
    await expect(
      freshIceServers(turn, async () => {
        throw new Error('offline');
      }),
    ).resolves.toBe(turn);
    await expect(freshIceServers(turn, async () => [])).resolves.toBe(turn);
  });
});
