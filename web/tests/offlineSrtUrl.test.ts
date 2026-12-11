import { srtStreamIdExample } from '../components/admin/Offline';

describe('srtStreamIdExample', () => {
  test('uses the raw key when that format is enabled or all formats are', () => {
    expect(srtStreamIdExample([])).toBe('STREAM_KEY');
    expect(srtStreamIdExample(['raw-key', 'publish:/live/<key>'])).toBe('STREAM_KEY');
  });

  test('falls back to the publish path and access control formats', () => {
    expect(srtStreamIdExample(['publish:/live/<key>'])).toBe('publish:/live/STREAM_KEY');
    expect(srtStreamIdExample(['#!::r=<app>/<key>,m=publish'])).toBe(
      '#!::r=live/STREAM_KEY,m=publish',
    );
  });
});
