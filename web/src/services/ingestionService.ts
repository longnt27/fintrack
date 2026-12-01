import { apiFetch, requireSuccess } from './apiClient';

export type ChannelKind = 'notification' | 'email';
export interface TrackingSettings {
    channels: { id: string; kind: ChannelKind; provider: string; suffix: string; enabled: boolean; deviceId?: string; emailId?: string; verifiedAt?: string; lastEventAt?: string; status: string; error: string }[];
    devices: { id: string; name: string }[];
    mailboxes: { id: string; name: string; status: string; error: string }[];
    gmailAvailable: boolean;
}

export async function ingestionRequest<T = void>(path: string, method = 'GET', data?: object): Promise<T> {
    const response = await apiFetch('/api/ingestion' + path, {
        method,
        ...(data ? { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(data) } : {}),
    });
    await requireSuccess(response);
    return response.status === 204 ? undefined as T : await response.json() as T;
}
