// Handwritten, typed companion to the generated API; uses the same management UI base.
import axios from 'axios'
import { installManagerAuthInterceptor, managerBasePath } from '@/auth'

export interface AgentKey {
  key_id: string;
  room_name: string;
  label: string;
  created_at: string;
  expires_at: string;
  ttl_seconds: number;
  sliding: boolean;
  active_connections: number;
  access_count: number;
  last_used_at?: string;
}

export interface AgentPrompt {
  room_name: string;
  request_url: string;
  prompt: string;
}

export interface AgentApprovalRequest {
  request_id: string;
  user_code: string;
  room_name: string;
  label: string;
  requested_ttl_seconds: number;
  requested_sliding: boolean;
  created_at: string;
  expires_at: string;
}

export interface ApproveAgentRequestPayload {
  ttl_seconds: number;
  sliding?: boolean;
  label?: string;
}

export interface UpdateAgentKeyPayload {
  ttl_seconds?: number;
  sliding?: boolean;
}

// Same-origin cookies (or browser-cached BasicAuth in basic mode); never set auth headers.
const api = axios.create({ timeout: 15000 })
installManagerAuthInterceptor(api)

function roomAgentBaseUrl(roomName: string): string {
  return `${managerBasePath}/api/agent/rooms/${encodeURIComponent(roomName)}`
}

export async function listAllAgentRequests(): Promise<AgentApprovalRequest[]> {
  const response = await api.get<{ requests?: AgentApprovalRequest[] }>(`${managerBasePath}/api/agent/requests`)
  return Array.isArray(response.data?.requests) ? response.data.requests : []
}

export async function listAllAgentKeys(): Promise<AgentKey[]> {
  const response = await api.get<{ keys?: AgentKey[] }>(`${managerBasePath}/api/agent/keys`)
  return Array.isArray(response.data?.keys) ? response.data.keys : []
}

export async function getAgentPrompt(roomName: string): Promise<AgentPrompt> {
  const response = await api.get<AgentPrompt>(`${roomAgentBaseUrl(roomName)}/prompt`)
  return response.data
}

export async function listAgentRequests(roomName: string): Promise<AgentApprovalRequest[]> {
  const response = await api.get<{ requests?: AgentApprovalRequest[] }>(`${roomAgentBaseUrl(roomName)}/requests`)
  return Array.isArray(response.data?.requests) ? response.data.requests : []
}

export async function approveAgentRequest(
  roomName: string,
  requestId: string,
  payload: ApproveAgentRequestPayload,
): Promise<AgentKey> {
  const label = payload.label ? payload.label.trim() : ''
  const body: Record<string, unknown> = { ttl_seconds: payload.ttl_seconds }
  if (typeof payload.sliding === 'boolean') body.sliding = payload.sliding
  if (label) body.label = label
  const response = await api.post<AgentKey>(
    `${roomAgentBaseUrl(roomName)}/requests/${encodeURIComponent(requestId)}/approve`,
    body,
  )
  return response.data
}

export async function denyAgentRequest(roomName: string, requestId: string): Promise<void> {
  await api.post(`${roomAgentBaseUrl(roomName)}/requests/${encodeURIComponent(requestId)}/deny`)
}

export async function listAgentKeys(roomName: string): Promise<AgentKey[]> {
  const response = await api.get<{ keys?: AgentKey[] }>(`${roomAgentBaseUrl(roomName)}/keys`)
  return Array.isArray(response.data?.keys) ? response.data.keys : []
}

export async function updateAgentKey(
  roomName: string,
  keyId: string,
  payload: UpdateAgentKeyPayload,
): Promise<AgentKey> {
  const body: UpdateAgentKeyPayload = {}
  if (typeof payload.ttl_seconds === 'number') body.ttl_seconds = payload.ttl_seconds
  if (typeof payload.sliding === 'boolean') body.sliding = payload.sliding
  const response = await api.patch<AgentKey>(
    `${roomAgentBaseUrl(roomName)}/keys/${encodeURIComponent(keyId)}`,
    body,
  )
  return response.data
}

export async function revokeAgentKey(roomName: string, keyId: string): Promise<void> {
  await api.delete(`${roomAgentBaseUrl(roomName)}/keys/${encodeURIComponent(keyId)}`)
}

export function agentErrorMessage(error: unknown): string {
  if (axios.isAxiosError(error) && error.response) {
    const data: unknown = error.response.data
    let detail = ''
    if (typeof data === 'string') {
      detail = data.trim()
    } else if (data && typeof data === 'object') {
      const body = data as { message?: unknown; error?: unknown }
      if (typeof body.message === 'string') detail = body.message
      else if (typeof body.error === 'string') detail = body.error
    }
    return `HTTP ${error.response.status}${detail ? `: ${detail}` : ''}`
  }
  return error instanceof Error ? error.message : 'Network request failed. Please retry.'
}
