import apiClient from './client'

export interface UserKey {
  id: string
  name: string
  role: 'user' | 'admin'
  enabled: boolean
  // Empty arrays mean unrestricted image-account authorization.
  allowed_plans: string[]
  allowed_routes: string[]
  allowed_group_ids: string[]
  created_at?: string | null
  last_used_at?: string | null
}

export interface UserKeysResponse {
  items: UserKey[]
  available_plans: string[]
  available_routes: string[]
}

export interface UserKeyCreatePayload {
  name: string
  allowed_plans: string[]
  allowed_routes: string[]
}

export interface UserKeyCreateResponse {
  item: UserKey
  raw_key: string
}

export interface UserKeyUpdatePayload {
  name?: string
  enabled?: boolean
  key?: string
  // Present (even empty) replaces the restriction; empty = unrestricted.
  allowed_plans?: string[]
  allowed_routes?: string[]
}

export interface UserKeyUpdateResponse {
  item: UserKey
}

export interface UserKeyDeleteResponse {
  deleted_id: string
}

export const userKeysApi = {
  list: () => apiClient.get<never, UserKeysResponse>('/api/auth/users'),

  create: (payload: UserKeyCreatePayload) =>
    apiClient.post<UserKeyCreatePayload, UserKeyCreateResponse>('/api/auth/users', payload),

  update: (keyId: string, updates: UserKeyUpdatePayload) =>
    apiClient.post<UserKeyUpdatePayload, UserKeyUpdateResponse>(`/api/auth/users/${keyId}`, updates),

  delete: (keyId: string) =>
    apiClient.delete<never, UserKeyDeleteResponse>(`/api/auth/users/${keyId}`),
}
