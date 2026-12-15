import React, { useEffect, useRef, useState } from 'react';
import { apiFetch } from '../api/client';

export function SendMoneyPage() {
  const [wallets, setWallets] = useState<any[]>([]);
  const [recipients, setRecipients] = useState<any[]>([]);
  const [transfers, setTransfers] = useState<any[]>([]);
  const [recipientId, setRecipientId] = useState('');
  const [amount, setAmount] = useState('50');
  const [quote, setQuote] = useState<any>(null);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [sending, setSending] = useState(false);
  // One idempotency key per send attempt: minted when the payload changes,
  // reused across retries of the same attempt, cleared only on success so
  // the next click is a new payment intent.
  const attemptRef = useRef<{ key: string; fingerprint: string } | null>(null);
  const sendingRef = useRef(false);

  const loadData = async () => {
    const [w, r, t] = await Promise.all([
      apiFetch('/wallets'),
      apiFetch('/recipients'),
      apiFetch('/transfers')
    ]);
    setWallets(w.wallets);
    setRecipients(r.recipients);
    setTransfers(t.transfers);
    if (r.recipients.length > 0 && !recipientId) {
      setRecipientId(r.recipients[0].id);
    }
  };

  useEffect(() => {
    loadData().catch((e) => setError(e.message));
  }, []);

  const fetchQuote = async () => {
    setError(null);
    const rec = recipients.find((r) => r.id === recipientId);
    if (!rec) return;
    try {
      const q = await apiFetch('/quotes', {
        method: 'POST',
        body: JSON.stringify({
          fromCurrency: 'USD',
          toCurrency: rec.currency,
          amount: Number(amount)
        })
      });
      setQuote(q);
    } catch (e: any) {
      setError(e.message);
    }
  };

  const handleSend = async () => {
    setError(null);
    setSuccess(null);
    if (!wallets[0] || !quote || sendingRef.current) return;
    const fingerprint = [wallets[0].id, recipientId, quote.quoteId].join('|');
    if (!attemptRef.current || attemptRef.current.fingerprint !== fingerprint) {
      attemptRef.current = { key: crypto.randomUUID(), fingerprint };
    }
    sendingRef.current = true;
    setSending(true);
    try {
      // Pricing (amount/fee/rate) is resolved server-side from the quote.
      const res = await apiFetch('/transfers', {
        method: 'POST',
        headers: { 'Idempotency-Key': attemptRef.current.key },
        body: JSON.stringify({
          senderWalletId: wallets[0].id,
          recipientId,
          quoteId: quote.quoteId
        })
      });
      const status = res.transfer?.status;
      if (!status || status === 'COMPLETED') {
        attemptRef.current = null;
        setSuccess('Transfer sent successfully!');
      } else if (status === 'FAILED') {
        attemptRef.current = null;
        setError('Transfer failed and the amount was refunded.');
      } else {
        // PROCESSING/QUEUED: outcome unresolved. Keep the attempt so a
        // retry replays this transfer instead of starting a new payment.
        setSuccess('Transfer is processing…');
      }
    } catch (e: any) {
      // Keep attemptRef: a manual retry reuses the same key, so the server
      // returns the original transfer instead of paying twice.
      setError(e.message);
      sendingRef.current = false;
      setSending(false);
      return;
    }
    // Refresh separately: a refresh failure must not make a completed send
    // look failed (which would invite a second payment under a new key).
    try {
      await loadData();
    } catch (e: any) {
      setError(e.message);
    } finally {
      sendingRef.current = false;
      setSending(false);
    }
  };

  const primaryWallet = wallets[0];

  return (
    <div style={{ maxWidth: 720, margin: '40px auto', padding: 24, background: '#fff', borderRadius: 12, boxShadow: '0 2px 8px rgba(0,0,0,0.06)' }}>
      <h1 style={{ marginTop: 0 }}>Grey — Send Money</h1>

      {primaryWallet && (
        <div style={{ padding: 16, background: '#f1f5f9', borderRadius: 8, marginBottom: 24 }}>
          <div style={{ fontSize: 13, color: '#64748b' }}>Available Balance ({primaryWallet.currency})</div>
          <div style={{ fontSize: 28, fontWeight: 700 }}>${Number(primaryWallet.balance).toFixed(2)}</div>
        </div>
      )}

      {error && (
        <div style={{ padding: 12, background: '#fee2e2', color: '#991b1b', borderRadius: 8, marginBottom: 16, whiteSpace: 'pre-wrap' }}>
          {error}
        </div>
      )}

      {success && (
        <div style={{ padding: 12, background: '#dcfce7', color: '#166534', borderRadius: 8, marginBottom: 16 }}>
          {success}
        </div>
      )}

      <div style={{ display: 'grid', gap: 12, marginBottom: 24 }}>
        <label>
          Recipient
          <select
            value={recipientId}
            onChange={(e) => setRecipientId(e.target.value)}
            style={{ display: 'block', width: '100%', padding: 10, marginTop: 4 }}
          >
            {recipients.map((r) => (
              <option key={r.id} value={r.id}>
                {r.bank_name} ({r.account_number}) — {r.currency}
              </option>
            ))}
          </select>
        </label>

        <label>
          Amount (USD)
          <input
            type="number"
            value={amount}
            onChange={(e) => setAmount(e.target.value)}
            style={{ display: 'block', width: '100%', padding: 10, marginTop: 4, boxSizing: 'border-box' }}
          />
        </label>

        <button onClick={fetchQuote} style={{ padding: 10, cursor: 'pointer' }}>
          Get Live FX Quote
        </button>

        {quote && (
          <div style={{ padding: 12, border: '1px solid #cbd5e1', borderRadius: 8 }}>
            <div>Rate: 1 USD = {quote.rate}</div>
            <div>Fee: ${quote.fee.toFixed(2)}</div>
            <div>Recipient Gets: <strong>{quote.payoutAmount.toLocaleString()}</strong></div>
            <button
              onClick={handleSend}
              disabled={sending}
              style={{ marginTop: 12, width: '100%', padding: 12, background: '#0f172a', color: '#fff', border: 'none', borderRadius: 6, cursor: 'pointer', opacity: sending ? 0.6 : 1 }}
            >
              {sending ? 'Sending…' : 'Confirm & Send'}
            </button>
          </div>
        )}
      </div>

      <h2>Recent Transfers</h2>
      <table style={{ width: '100%', borderCollapse: 'collapse', fontSize: 14 }}>
        <thead>
          <tr style={{ textAlign: 'left', borderBottom: '1px solid #e2e8f0' }}>
            <th style={{ padding: 8 }}>Recipient</th>
            <th style={{ padding: 8 }}>Amount</th>
            <th style={{ padding: 8 }}>Status</th>
          </tr>
        </thead>
        <tbody>
          {transfers.map((t) => (
            <tr key={t.id} style={{ borderBottom: '1px solid #f1f5f9' }}>
              <td style={{ padding: 8 }}>{t.recipient?.bank_name || t.recipient_id}</td>
              <td style={{ padding: 8 }}>${Number(t.amount).toFixed(2)}</td>
              <td style={{ padding: 8 }}>{t.status}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
