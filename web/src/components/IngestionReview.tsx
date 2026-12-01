import { Alert, Button, List, Modal, Space } from 'antd';
import { useState } from 'react';
import { ingestionRequest } from '@/services/ingestionService';

type Event = { id: string; provider: string; reason: string; receivedAt: string; body: string | null };
const reasons: Record<string, string> = {
    unknown_format: 'Unsupported message format',
    uncertain_transfer: 'Transfer destination or direction is uncertain',
    account_or_currency_mismatch: 'Account digits or currency do not match',
    channel_unavailable: 'Tracking channel is disabled or unavailable',
    conflicting_reference: 'A matching reference reported a different amount',
    posting_failed: 'Could not post to the ledger',
    expired: 'The message exceeded the retention period',
    invalid_event_time: 'The transaction date is in the future',
};

export default function IngestionReview() {
    const [open, setOpen] = useState(false);
    const [events, setEvents] = useState<Event[]>([]);
    const [error, setError] = useState('');
    const [busy, setBusy] = useState(false);
    const load = async (id?: string, action?: string) => {
        setBusy(true);
        setError('');
        try {
            if (id) await ingestionRequest('/review/' + id, 'PUT', { action });
            setEvents(await ingestionRequest<Event[]>('/review'));
        } catch { setError('Could not update the ingestion review list. Try again.'); }
        finally { setBusy(false); }
    };
    return <>
        <Button onClick={() => { setOpen(true); void load(); }}>Unposted bank events</Button>
        <Modal open={open} onCancel={() => setOpen(false)} footer={null} title="Unposted bank events">
            {!!error && <Alert type="error" message={error} />}
            <Button loading={busy} onClick={() => void load()}>Refresh</Button>
            <List loading={busy} dataSource={events} locale={{ emptyText: 'No events waiting for review.' }} renderItem={event => <List.Item>
                <Space direction="vertical" style={{ width: '100%' }}>
                    <strong>{reasons[event.reason] ?? 'Could not interpret bank event'}</strong>
                    <span>{event.provider} · {new Date(event.receivedAt).toLocaleString()}</span>
                    {event.body && <details><summary>Show bank message</summary><pre style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>{event.body}</pre></details>}
                    <Space>
                        <Button disabled={busy || !event.body} onClick={() => void load(event.id, 'retry')}>Retry</Button>
                        <Button danger disabled={busy} onClick={() => { if (window.confirm('Discard this bank event?')) void load(event.id, 'discard'); }}>Discard</Button>
                    </Space>
                </Space>
            </List.Item>} />
        </Modal>
    </>;
}
