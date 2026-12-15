const API_BASE = import.meta.env.VITE_API_BASE || 'http://localhost:4000/api';

// The host app registers how to obtain a short-lived bearer token from the
// external login flow. Until one is registered, requests carry no
// Authorization header and the API will reject them with 401.
let accessTokenProvider: (() => string | null) | null = null;

export function setAccessTokenProvider(fn: (() => string | null) | null) {
  accessTokenProvider = fn;
}

export async function apiFetch(path: string, options: RequestInit = {}) {
  const token = accessTokenProvider?.() ?? null;
  const res = await fetch(`${API_BASE}${path}`, {
    ...options,
    headers: {
      'Content-Type': 'application/json',
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(options.headers || {})
    }
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(data.error || 'Request failed');
  }
  return data;
}
