import { useState } from 'react';
import { Text } from 'react-native';
import type { FinTrackClient, LedgerRow } from '@fintrack/client';
import { Button, ErrorText, Field, Picker, styles } from './ui';

export default function TransactionClassification({ api, row, categories, onSaved }: {
  api: FinTrackClient; row: LedgerRow; categories: LedgerRow[]; onSaved: () => Promise<void>;
}) {
  const [category, setCategory] = useState(row.category ?? '');
  const [detail, setDetail] = useState(row.detail ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const usedCategories = categories.filter(c => c.type === row.type).map(c => ({ id: c._id, name: c.name ?? c._id }));
  async function save(rule: boolean) {
    if (busy) return;
    setBusy(true); setError('');
    try {
      const headers: Record<string, string> = { 'Content-Type': 'application/json' };
      if (!rule) headers['If-Match'] = '"' + row.lastUpdate + '"';
      const body = rule ? { category: usedCategories.find(c => c.id === category && c.name !== "Uncategorized")?.id ?? "", detail } : {
        ...row, category, detail,
        sourceAccount: row.sourceAccount || '000000000000000000000000',
        destinationAccount: row.destinationAccount || '000000000000000000000000',
      };
      await api.request(rule ? '/api/ingestion/rules/' + row._id : '/api/transactions/update/' + row._id,
        { method: 'PUT', headers, body: JSON.stringify(body) });
      await onSaved();
    } catch (cause) { setError(cause instanceof Error ? cause.message : 'Could not save.'); }
    finally { setBusy(false); }
  }
  return <>
    {row.ingestion?.needsReview && <Text style={styles.muted}>Needs review</Text>}
    {row.ingestion?.predictedCategory && <Text style={styles.muted}>Suggested category {usedCategories.find(c => c.id === row.ingestion?.predictedCategory)?.name ?? 'Unavailable'} ({Math.round(row.ingestion.categoryConfidence * 100)}%)</Text>}
    {!!row.ingestion?.predictedDetail && <Text style={styles.muted}>Suggested detail {row.ingestion.predictedDetail} ({Math.round(row.ingestion.detailConfidence * 100)}%)</Text>}
    {row.type !== 'transfer' && <Picker label="Category" value={category} onChange={setCategory} options={usedCategories} />}
    <Field label="Detail" value={detail} onChangeText={setDetail} maxLength={120} />
    <ErrorText error={error} />
    <Button title="Save category and detail" disabled={busy || (category === row.category && detail === (row.detail ?? ''))} onPress={() => void save(false)} />
    {row.ingestion && row.type !== 'transfer' && <Button title="Always use these labels for this counterparty" secondary
      disabled={busy || (!detail.trim() && usedCategories.find(c => c.id === category)?.name === 'Uncategorized')} onPress={() => void save(true)} />}
  </>;
}
