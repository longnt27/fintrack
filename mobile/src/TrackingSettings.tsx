import { useEffect, useState } from 'react';
import { Linking, Text } from 'react-native';
import type { FinTrackClient } from '@fintrack/client';
import { Button, Card, ErrorText, Field, Notice, Picker, Sheet, styles } from './ui';

type Channel = { id: string; provider: string; kind: string; status: string; suffix: string; enabled: boolean; deviceId?: string; emailId?: string; verifiedAt?: string; lastEventAt?: string; error: string };
type Settings = { channels: Channel[]; devices: { id: string; name: string }[]; mailboxes: { id: string; name: string; status: string; error: string }[]; gmailAvailable: boolean };
const banks = [{ id: 'techcombank', name: 'Techcombank' }, { id: 'cake', name: 'Cake credit card' }, { id: 'vpbank', name: 'VPBank credit card' }];

export default function TrackingSettings({ api, account, close }: { api: FinTrackClient; account: string; close: () => void }) {
  const [settings, setSettings] = useState<Settings>(); const [busy, setBusy] = useState(false); const [error, setError] = useState('');
  const [kind, setKind] = useState('notification'); const [provider, setProvider] = useState('techcombank'); const [suffix, setSuffix] = useState('');
  const [deviceId, setDeviceId] = useState(''); const [deviceName, setDeviceName] = useState('iPhone');
  const [emailId, setEmailId] = useState(''); const [sender, setSender] = useState('');
  const [issued, setIssued] = useState<{ id: string; token: string }>();
  const [testChannel, setTestChannel] = useState('');
  const path = '/api/ingestion/accounts/' + account;

  useEffect(() => {
    let current = true;
    void api.request(path).then(result => { if (current) setSettings(JSON.parse(result.text)); })
      .catch(() => { if (current) setError('Could not load tracking settings. Try Refresh status.'); });
    return () => { current = false; };
  }, [api, path]);

  async function request(route: string, method: string, data?: object) {
    return api.request('/api/ingestion' + route, { method, ...(data ? { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data) } : {}) });
  }
  async function run(action?: () => Promise<unknown>) {
    if (busy) return;
    setBusy(true); setError('');
    try {
      await action?.();
      setSettings(JSON.parse((await api.request(path)).text));
    } catch { setError('Could not complete that action. Check the connection and refresh status.'); }
    finally { setBusy(false); }
  }
  async function authorize(id = '') {
    const { url } = JSON.parse((await request('/gmail/connect', 'POST', { id, consent: true })).text);
    if (new URL(url).origin !== 'https://accounts.google.com') throw new Error('Unexpected consent URL');
    await Linking.openURL(url);
  }

  return <Sheet title="Automatic tracking" close={close} busy={busy}>
    <Button title="Refresh status" secondary disabled={busy} onPress={() => void run()} />
    <ErrorText error={error} />
    {settings?.channels.length === 0 && <Notice>No tracking channels connected.</Notice>}
    {settings?.channels.map(channel => <Card key={channel.id}>
      <Text style={styles.title}>{banks.find(b => b.id === channel.provider)?.name} •••• {channel.suffix}</Text>
      <Text style={styles.text}>{channel.kind === 'email' ? 'Gmail' : 'iPhone notification'}. {channel.status === 'connected' ? 'Verified' : channel.status}.</Text>
      <Text style={styles.muted}>Last received {channel.lastEventAt ? new Date(channel.lastEventAt).toLocaleString() : 'never'}</Text>
      {!!channel.error && <Text style={styles.muted}>Connection needs attention. Refresh or reconnect.</Text>}
      <Button title={channel.enabled ? 'Disable channel' : 'Enable channel'} secondary disabled={busy} onPress={() => void run(() => request('/channels/' + channel.id, 'PUT', { enabled: !channel.enabled }))} />
      {channel.kind === 'notification' && <>
        <Button title="Test notification delivery" secondary onPress={() => setTestChannel(channel.id)} />
        <Button title="Replace device token" secondary disabled={busy} onPress={() => void run(async () => {
          setIssued(JSON.parse((await request('/channels/' + channel.id, 'PUT', { newDevice: deviceName || 'iPhone' })).text));
        })} />
        {channel.deviceId && channel.status !== 'revoked' && <Button title="Revoke device" secondary disabled={busy} onPress={() => void run(() => request('/devices/' + channel.deviceId, 'DELETE'))} />}
      </>}
      {channel.kind === 'email' && channel.emailId && <Button title="Check mailbox" secondary disabled={busy} onPress={() => void run(() => request('/gmail/' + channel.emailId + '/poll', 'PUT'))} />}
    </Card>)}
    {!!issued?.token && <Card>
      <Text style={styles.title}>Save the device token now</Text>
      <Text selectable style={styles.text}>{issued.token}</Text>
      <Button title="Continue to delivery test" secondary onPress={() => { setTestChannel(issued.id); setIssued(undefined); }} />
    </Card>}
    {!!testChannel && <Card>
      <Text style={styles.title}>Test notification delivery</Text>
      <Text style={styles.text}>Send a test POST from your Shortcut with this channel ID and the X-Ingestion-Token header.</Text>
      <Text selectable style={styles.text}>{testChannel}</Text>
      <Text style={styles.muted}>Include a fresh deliveryId and set test to true. Refresh status to see verification. A successful test confirms delivery.</Text>
    </Card>}
    {settings?.gmailAvailable && <>
      <Notice>Gmail connection requests read-only mailbox access. FinTrack checks sender and subject headers and reads matching bank alerts.</Notice>
      <Button title="Authorize Gmail read access" disabled={busy} onPress={() => void run(() => authorize())} />
      {settings.mailboxes.map(mailbox => <Card key={mailbox.id}>
        <Text style={styles.text}>{mailbox.name || 'Gmail connection'} · {mailbox.status}</Text>
        <Button title="Reconnect Gmail" secondary disabled={busy} onPress={() => void run(() => authorize(mailbox.id))} />
        <Button title="Disconnect Gmail" secondary disabled={busy || mailbox.status === 'disabled'} onPress={() => void run(() => request('/gmail/' + mailbox.id, 'DELETE'))} />
      </Card>)}
    </>}
    {settings && <Card>
      <Text style={styles.title}>Add a tracking channel</Text>
      <Picker label="Channel" value={kind} onChange={setKind} options={[{ id: 'notification', name: 'iPhone notification' }, { id: 'email', name: 'Gmail' }]} />
      <Picker label="Bank" value={provider} onChange={setProvider} options={banks} />
      <Field label="Last four digits of account or card" value={suffix} onChangeText={setSuffix} keyboardType="number-pad" maxLength={4} />
      {kind === 'notification' ? <>
        <Picker label="Shortcut device" value={deviceId} onChange={setDeviceId} options={[{ id: '', name: 'Create a device token' }, ...settings.devices]} />
        {!deviceId && <Field label="Device name" value={deviceName} onChangeText={setDeviceName} maxLength={80} />}
      </> : <>
        <Picker label="Authorized mailbox" value={emailId} onChange={setEmailId} options={settings.mailboxes.filter(m => m.status === 'connected')} />
        <Field label="Exact bank sender email" value={sender} onChangeText={setSender} autoCapitalize="none" keyboardType="email-address" maxLength={254} />
      </>}
      <Button title="Add tracking channel" disabled={busy || !/^\d{4}$/.test(suffix) || (kind === 'email' && (!emailId || !sender.trim()))} onPress={() => void run(async () => {
        const created = JSON.parse((await api.request(path + '/channels', { method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ kind, provider, suffix, deviceId, deviceName, emailId, sender }) })).text);
        if (created.token) setIssued(created);
        if (kind === 'notification') setTestChannel(created.id);
      })} />
    </Card>}
  </Sheet>;
}
