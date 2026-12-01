/// <reference types="vite/client" />

// Lightweight API client for the StarStack REST endpoints.
export interface Entry {
  name: string;
  is_dir: boolean;
  size: number;
  mtime: string;
}

export interface UserInfo {
  id: number;
  username: string;
  is_admin: boolean;
}

export interface Session {
  access_token: string;
  refresh_token: string;
  user: UserInfo;
}

function baseURL(): string {
  return import.meta.env.VITE_API_BASE ?? '';
}

/** fetch with Authorization header so tokens never leak into URLs/logs. */
export function authedFetch(url: string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  if (accessToken && !headers.has('Authorization')) headers.set('Authorization', `Bearer ${accessToken}`);
  return fetch(url, { ...init, headers });
}

let accessToken = '';
let refreshToken = '';

export function saveBlob(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url; a.download = name; a.click();
  URL.revokeObjectURL(url);
}

// Client-side LRU cache for thumbnail URLs with eviction. Virtualized grids
// mount/unmount cells as you scroll; keeping the URL reuses the browser's HTTP
// cache (identical URL + Cache-Control: max-age) so scrolled-back items load
// instantly instead of re-requesting.
const thumbLru = new Map<string, string>();
const THUMB_LRU_MAX = 800;
let thumbRev = 0; // bumped on rotation so browsers don't serve stale cached thumbs
export function bumpThumbs() { thumbRev++; thumbLru.clear(); }
export function thumbSrc(scope: string, path: string, size: number, q = 60): string {
  const pre = api.preview.thumbURL(scope, path, size, q);
  const key = scope + '\u0000' + path + '\u0000' + size + '\u0000' + q + '\u0000' + thumbRev;
  const hit = thumbLru.get(key);
  if (hit) {
    thumbLru.delete(key);
    thumbLru.set(key, hit);
    return hit;
  }
  thumbLru.set(key, pre);
  if (thumbLru.size > THUMB_LRU_MAX) {
    thumbLru.delete(thumbLru.keys().next().value!);
  }
  return pre;
}

export function setTokens(a: string, r: string) { accessToken = a; refreshToken = r; }
export function getAccess(): string { return accessToken; }
export function getRefresh(): string { return refreshToken; }
export function clearTokens() { accessToken = ''; refreshToken = ''; }

async function request<T>(method: string, url: string, body?: unknown): Promise<T> {
  const send = (token: string) => {
    const headers: Record<string, string> = {};
    if (body !== undefined && !(body instanceof FormData)) headers['Content-Type'] = 'application/json';
    if (token) headers['Authorization'] = `Bearer ${token}`;
    return fetch(baseURL() + url, {
      method,
      headers,
      body: body === undefined ? undefined : body instanceof FormData ? body : JSON.stringify(body),
    });
  };
  let res = await send(accessToken);
  // The access token lives 15 minutes; refresh it once and replay instead of
  // surfacing an error the user would have to fix by reloading the page.
  if (res.status === 401 && refreshToken && !url.startsWith('/api/auth/')) {
    if (await refreshSession()) res = await send(accessToken);
  }
  if (!res.ok) {
    let msg = res.statusText;
    try { msg = (await res.json()).error ?? msg; } catch { /* ignore */ }
    throw new Error(msg);
  }
  if (res.status === 204) return undefined as T;
  return (await res.json()) as T;
}

export interface TrashItem {
  id: number;
  orig_path: string;
  is_dir: boolean;
  size: number;
  deleted_at: string;
}

export interface Share {
  id: number;
  token: string;
  scope: string;
  path: string;
  expires_at: string;
  allow_down: boolean;
  max_uses: number;
  used: number;
  created_at: string;
}

export interface UserRow {
  id: number;
  username: string | null;
  is_admin: boolean;
  disabled: boolean;
}

/** A recursive-search hit, with its full virtual path. */
export interface SearchHit extends Entry {
  path: string;
}

/** Metadata for a public (no-login) share page. */
export interface PublicMeta {
  token: string;
  name: string;
  is_dir: boolean;
  password_required: boolean;
  allow_down: boolean;
  expires_at: string;
  max_uses: number;
  used: number;
}

export interface PublicEntry extends Entry {
  path: string;
}

export interface UploadResult {
  name: string;
  original: string;
  size: number;
  renamed: boolean;
}

// Single-flight refresh: refresh tokens rotate on use, so concurrent 401s must
// share one call instead of rotating in parallel and invalidating each other.
let refreshInFlight: Promise<boolean> | null = null;

function refreshSession(): Promise<boolean> {
  if (refreshInFlight) return refreshInFlight;
  refreshInFlight = (async () => {
    if (!refreshToken) return false;
    try {
      const s = await request<Session>('POST', '/api/auth/refresh', { refresh_token: refreshToken });
      setTokens(s.access_token, s.refresh_token);
      return true;
    } catch {
      clearTokens(); // dead session: stop retrying and fall back to the login screen
      return false;
    }
  })().finally(() => { refreshInFlight = null; });
  return refreshInFlight;
}

/** Attempt to refresh the access token using the stored refresh token. */
export function tryRefresh(): Promise<boolean> {
  return refreshSession();
}

export const api = {
  tryRefresh,
  login: (u: string, p: string) =>
    request<Session>('POST', '/api/auth/login', { username: u, password: p }),
  logout: () => request('POST', '/api/auth/logout', { refresh_token: refreshToken }),

  list: (scope: string, path: string) =>
    request<{ entries: Entry[] }>(`GET`, `/api/fs/list?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}`),
  search: (scope: string, path: string, q: string) =>
    request<{ query: string; results: SearchHit[]; truncated: boolean }>(
      'GET', `/api/fs/search?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}&q=${encodeURIComponent(q)}`),
  mkdir: (scope: string, path: string) =>
    request('POST', `/api/fs/mkdir?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}`),
  rename: (scope: string, path: string, newName: string) =>
    request('POST', '/api/fs/rename', { scope, path, new_name: newName }),
  move: (scope: string, path: string, newParent: string) =>
    request('POST', '/api/fs/move', { scope, path, new_parent: newParent }),
  copy: (scope: string, path: string, newParent: string) =>
    request('POST', '/api/fs/copy', { scope, path, new_parent: newParent }),
  remove: (scope: string, path: string) =>
    request('POST', '/api/fs/delete', { scope, path }),

  trash: {
    list: () => request<{ trash: TrashItem[] }>('GET', '/api/trash/list'),
    restore: (id: number) => request('POST', '/api/trash/restore', { id }),
    purge: (id: number) => request<void>('POST', '/api/trash/purge', { id }),
    empty: () => request<{ purged: number }>('POST', '/api/trash/empty', {}),
  },

  preview: {
    thumbURL: (scope: string, path: string, size = 96, q = 70) =>
      `${baseURL()}/api/preview/thumb?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}&size=${size}&q=${q}&rev=${thumbRev}&auth=${encodeURIComponent(accessToken)}`,
    rawURL: (scope: string, path: string) =>
      `${baseURL()}/api/preview/raw?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}&rev=${thumbRev}&auth=${encodeURIComponent(accessToken)}`,
    async text(scope: string, path: string): Promise<string> {
      const res = await authedFetch(`${baseURL()}/api/preview/raw?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}`);
      if (!res.ok) throw new Error('Preview failed');
      return res.text();
    },
  },

  rotate: (scope: string, paths: string[], angle: number) =>
    request<{ rotated: { path: string; ok?: boolean; error?: string }[] }>('POST', '/api/preview/rotate', { scope, paths, angle }),

  share: {
    list: () => request<{ shares: Share[] }>('GET', '/api/share/list'),
    create: (p: { scope: string; path: string; password?: string; expires_at?: number; allow_down?: boolean; max_uses?: number }) =>
      request<{ token: string }>('POST', '/api/share', p),
    remove: (token: string) => request<void>('DELETE', `/api/share/${token}`),
    publicList: (token: string, pw?: string) =>
      request<{ entries: Entry[] }>(`GET`, `/api/share/${token}/list${pw ? `?pw=${encodeURIComponent(pw)}` : ''}`),
  },

  users: {
    list: () => request<{ users: UserRow[] }>('GET', '/api/users'),
    create: (u: string, p: string, admin: boolean) =>
      request('POST', '/api/users', { username: u, password: p, is_admin: admin }),
    setState: (id: number, disabled: boolean) =>
      request('PATCH', `/api/users/${id}/state`, { disabled }),
    resetPassword: (id: number, pw: string) =>
      request('POST', `/api/users/${id}/password`, { password: pw }),
    delete: (id: number) => request('DELETE', `/api/users/${id}`),
  },
  me: () => request<UserRow>('GET', '/api/me'),
  downloadURL: (scope: string, path: string) =>
    `${baseURL()}/api/fs/download?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}`,

  async downloadBlob(scope: string, path: string, name: string): Promise<void> {
    const res = await authedFetch(`${baseURL()}/api/fs/download?scope=${encodeURIComponent(scope)}&path=${encodeURIComponent(path)}`);
    if (!res.ok) throw new Error('Download failed');
    return saveBlob(await res.blob(), name);
  },
  /** Download multiple paths as a single zip archive. */
  async zipDownload(scope: string, paths: string[], name = 'selected.zip'): Promise<void> {
    const q = `scope=${encodeURIComponent(scope)}` + paths.map((p) => `&path=${encodeURIComponent(p)}`).join('');
    const res = await authedFetch(`${baseURL()}/api/fs/zip?${q}`);
    if (!res.ok) { let m = res.statusText; try { m = (await res.json()).error ?? m; } catch { /* ignore */ } throw new Error(m); }
    return saveBlob(await res.blob(), name);
  },

  /** Anonymous public-share endpoints (no login; guarded by token + password). */
  public: {
    meta: (token: string) =>
      request<PublicMeta>('GET', `/api/public/${encodeURIComponent(token)}`),
    list: (token: string, path: string, pw: string) =>
      request<{ path: string; entries: PublicEntry[]; allow_down: boolean }>(
        'GET',
        `/api/public/${encodeURIComponent(token)}/list?path=${encodeURIComponent(path)}${pw ? `&pw=${encodeURIComponent(pw)}` : ''}`),
    check: (token: string, pw: string) =>
      request<void>('GET', `/api/public/${encodeURIComponent(token)}/check?pw=${encodeURIComponent(pw)}`),
    fileURL: (token: string, path: string, pw: string, inline = false) =>
      `${baseURL()}/api/public/${encodeURIComponent(token)}/file?path=${encodeURIComponent(path)}${pw ? `&pw=${encodeURIComponent(pw)}` : ''}${inline ? '&inline=1' : ''}`,
    thumbURL: (token: string, path: string, pw: string, size = 128) =>
      `${baseURL()}/api/public/${encodeURIComponent(token)}/thumb?path=${encodeURIComponent(path)}&size=${size}${pw ? `&pw=${encodeURIComponent(pw)}` : ''}`,
    zipURL: (token: string, path: string, pw: string) =>
      `${baseURL()}/api/public/${encodeURIComponent(token)}/zip?path=${encodeURIComponent(path)}${pw ? `&pw=${encodeURIComponent(pw)}` : ''}`,
  },
};

/**
 * Upload a single file with progress reporting. Uploading one at a time keeps
 * the multipart body small and lets each file succeed/fail independently.
 */
export function uploadOne(
  scope: string,
  dir: string,
  file: File,
  onProgress?: (loaded: number, total: number) => void,
): Promise<UploadResult> {
  return new Promise((resolve, reject) => {
    const send = (retried: boolean) => {
      const xhr = new XMLHttpRequest();
      xhr.open('POST', `${baseURL()}/api/fs/upload?scope=${encodeURIComponent(scope)}&dir=${encodeURIComponent(dir)}`);
      if (accessToken) xhr.setRequestHeader('Authorization', `Bearer ${accessToken}`);
      xhr.upload.onprogress = (e) => {
        if (e.lengthComputable && onProgress) onProgress(e.loaded, e.total);
      };
      xhr.onerror = () => reject(new Error('Network error during upload'));
      xhr.onload = () => {
        if (xhr.status === 401 && !retried) {
          tryRefresh()
            .then((ok) => { if (ok) send(true); else reject(new Error('Session expired')); })
            .catch(() => reject(new Error('Session expired')));
          return;
        }
        let body: { uploaded?: Array<{ name: string; original?: string; size?: number; renamed?: boolean; error?: string }>; error?: string } | null = null;
        try { body = JSON.parse(xhr.responseText); } catch { /* ignore */ }
        if (xhr.status < 200 || xhr.status >= 300) {
          reject(new Error(body?.error ?? xhr.statusText ?? 'Upload failed'));
          return;
        }
        const up = body?.uploaded?.[0];
        if (!up || up.error) {
          reject(new Error(up?.error ?? 'Upload failed'));
          return;
        }
        resolve({
          name: up.name,
          original: up.original ?? up.name,
          size: up.size ?? file.size,
          renamed: !!up.renamed,
        });
      };
      const fd = new FormData();
      fd.append('files', file, file.name);
      xhr.send(fd);
    };
    send(false);
  });
}
