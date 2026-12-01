import { Alert, Button, Form, Input, Modal, Select, Space, Tag, Typography } from 'antd';
import { useEffect, useState } from 'react';
import { type ChannelKind, ingestionRequest, type TrackingSettings } from '@/services/ingestionService';

const providers = [
    { value: 'techcombank', label: 'Techcombank' },
    { value: 'cake', label: 'Cake credit card' },
    { value: 'vpbank', label: 'VPBank credit card' },
];
const statusText: Record<string, string> = { connected: 'Verified', unverified: 'Awaiting delivery', revoked: 'Device revoked', disabled: 'Disabled', pending: 'Awaiting consent', error: 'Reconnect required' };
type Token = { id: string; token: string };

export default function AccountTracking({ id, name, close }: { id: string; name: string; close: () => void }) {
    const [settings, setSettings] = useState<TrackingSettings>();
    const [error, setError] = useState('');
    const [busy, setBusy] = useState(false);
    const [token, setToken] = useState<Token>();
    const [testChannel, setTestChannel] = useState('');
    const [form] = Form.useForm();
    const kind = Form.useWatch<ChannelKind>('kind', form) ?? 'notification';
    const device = Form.useWatch<string>('deviceId', form);
    const path = '/accounts/' + id;
    useEffect(() => {
        let mounted = true;
        void ingestionRequest<TrackingSettings>(path).then(value => { if (mounted) setSettings(value); })
            .catch(() => { if (mounted) setError('Could not load tracking settings. Try Refresh.'); });
        return () => { mounted = false; };
    }, [path]);

    async function run(action?: () => Promise<unknown>) {
        if (busy) return;
        setBusy(true);
        setError('');
        try {
            await action?.();
            setSettings(await ingestionRequest<TrackingSettings>(path));
        } catch {
            setError('Could not complete that action. Check the selected account, connection, or existing channel and try again.');
        } finally { setBusy(false); }
    }

    async function connect(id = '') {
        const { url } = await ingestionRequest<{ url: string }>('/gmail/connect', 'POST', { id, consent: true });
        const authorize = new URL(url);
        if (authorize.origin !== 'https://accounts.google.com') throw new Error('Invalid consent URL');
        window.location.assign(authorize.href);
    }

    return <Modal open title={`Automatic tracking for ${name}`} footer={null} onCancel={close} width={580}>
        <Space direction="vertical" size="middle" style={{ display: 'flex' }}>
            <Button loading={busy} onClick={() => void run()}>Refresh status</Button>
            {!!error && <Alert type="error" message={error} />}
            {settings?.channels.length === 0 && <Typography.Text type="secondary">No tracking channels connected.</Typography.Text>}
            {settings?.channels.map(channel => <section key={channel.id} style={{ borderBottom: '1px solid #dce5e9', paddingBottom: 12 }}>
                <Typography.Text strong>{providers.find(bank => bank.value === channel.provider)?.label} •••• {channel.suffix}</Typography.Text>
                {' '}<Tag>{channel.kind}</Tag><Tag color={channel.status === 'connected' ? 'green' : 'default'}>{statusText[channel.status] ?? channel.status}</Tag>
                <div>Last received {channel.lastEventAt ? new Date(channel.lastEventAt).toLocaleString() : 'never'}</div>
                {channel.error && <div>Connection needs attention. Refresh or reconnect.</div>}
                <Space wrap>
                    <Button size="small" disabled={busy} onClick={() => void run(() => ingestionRequest('/channels/' + channel.id, 'PUT', { enabled: !channel.enabled }))}>{channel.enabled ? 'Disable' : 'Enable'}</Button>
                    {channel.kind === 'notification' && <>
                        <Button size="small" onClick={() => setTestChannel(channel.id)}>Test delivery</Button>
                        <Button size="small" disabled={busy} onClick={() => void run(async () => setToken(await ingestionRequest<Token>('/channels/' + channel.id, 'PUT', { newDevice: 'Replacement Shortcut' })))}>Replace token</Button>
                        {channel.deviceId && channel.status !== 'revoked' && <Button size="small" danger disabled={busy} onClick={() => {
                            if (window.confirm('Revoke this device for all of its notification channels?')) void run(() => ingestionRequest('/devices/' + channel.deviceId, 'DELETE'));
                        }}>Revoke device</Button>}
                    </>}
                    {channel.kind === 'email' && channel.emailId && <Button size="small" disabled={busy} onClick={() => void run(() => ingestionRequest('/gmail/' + channel.emailId + '/poll', 'PUT'))}>Check mailbox</Button>}
                </Space>
            </section>)}
            {token?.token && <Alert type="info" message="Save the device token now" description={<>
                <div>Send it in the X-Ingestion-Token header from your Shortcut.</div>
                <Typography.Paragraph copyable style={{ overflowWrap: 'anywhere' }}>{token.token}</Typography.Paragraph>
                <Button onClick={() => { setTestChannel(token.id); setToken(undefined); }}>Continue to delivery test</Button>
            </>} />}
            {testChannel && <Alert type="info" message="Test notification delivery" description={<>
                <div>Send this JSON with your device token, then refresh status.</div>
                <Typography.Paragraph copyable style={{ overflowWrap: 'anywhere' }}>{JSON.stringify({ channelId: testChannel, deliveryId: crypto.randomUUID(), test: true })}</Typography.Paragraph>
                <div>Verification confirms the Shortcut can deliver events. Bank coverage varies by message format.</div>
            </>} />}
            {settings?.gmailAvailable && <section>
                <Typography.Paragraph>Gmail connection requests read-only access. FinTrack checks sender and subject headers and reads matching bank alerts.</Typography.Paragraph>
                <Button disabled={busy} onClick={() => void run(() => connect())}>Authorize Gmail read access</Button>
                {settings.mailboxes.map(mailbox => <div key={mailbox.id} style={{ marginTop: 10 }}>
                    <Space wrap>{mailbox.name || 'Gmail connection'} <Tag>{statusText[mailbox.status] ?? mailbox.status}</Tag>
                        <Button size="small" disabled={busy} onClick={() => void run(() => connect(mailbox.id))}>Reconnect</Button>
                        <Button size="small" disabled={busy || mailbox.status === 'disabled'} onClick={() => void run(() => ingestionRequest('/gmail/' + mailbox.id, 'DELETE'))}>Disconnect</Button>
                    </Space>
                </div>)}
            </section>}
            {settings && <Form form={form} layout="vertical" initialValues={{ kind: 'notification', deviceId: '', deviceName: 'iPhone' }} onFinish={values => void run(async () => {
                const created = await ingestionRequest<Token>(path + '/channels', 'POST', values);
                if (created.token) setToken(created);
                setTestChannel(values.kind === 'notification' ? created.id : '');
            })}>
                <Form.Item label="Channel" name="kind"><Select options={[{ value: 'notification', label: 'iPhone notification' }, { value: 'email', label: 'Gmail' }]} /></Form.Item>
                <Form.Item label="Bank" name="provider" rules={[{ required: true }]}><Select options={providers} /></Form.Item>
                <Form.Item label="Last four digits of the bank account or card" name="suffix" rules={[{ required: true, pattern: /^\d{4}$/ }]}><Input inputMode="numeric" maxLength={4} /></Form.Item>
                {kind === 'notification' ? <>
                    <Form.Item label="Shortcut device" name="deviceId"><Select options={[{ value: '', label: 'Create a device token' }, ...settings.devices.map(d => ({ value: d.id, label: d.name }))]} /></Form.Item>
                    {!device && <Form.Item label="Device name" name="deviceName" rules={[{ required: true }]}><Input maxLength={80} /></Form.Item>}
                </> : <>
                    <Form.Item label="Authorized mailbox" name="emailId" rules={[{ required: true }]}><Select options={settings.mailboxes.filter(m => m.status === 'connected').map(m => ({ value: m.id, label: m.name }))} /></Form.Item>
                    <Form.Item label="Exact bank sender email" name="sender" rules={[{ required: true, type: 'email' }]}><Input maxLength={254} /></Form.Item>
                </>}
                <Button type="primary" htmlType="submit" disabled={busy}>Add tracking channel</Button>
            </Form>}
        </Space>
    </Modal>;
}
