// Handwritten, typed companion to the generated API; uses the same management UI base.
import axios from 'axios'
import { installManagerAuthInterceptor, managerBasePath } from '@/auth'

export interface AgentKey {
  key_id: string;
  room_name: string;
  label: string;
  created_at: string;
  expires_at: string;
  active_connections: number;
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
  created_at: string;
  expires_at: string;
}

export interface ApproveAgentRequestPayload {
  ttl_seconds: number;
  label?: string;
}

// Same-origin cookies (or browser-cached BasicAuth in basic mode); never set auth headers.
const api = axios.create({ timeout: 15000 })
installManagerAuthInterceptor(api)

function roomAgentBaseUrl(roomName: string): string {
  return `${managerBasePath}/api/agent/rooms/${encodeURIComponent(roomName)}`
}

export async function getAgentPrompt(roomName: string): Promise<AgentPrompt> {
  const response = await api.get<AgentPrompt>(`${roomAgentBaseUrl(roomName)}/prompt`)
  return response.data
}

export async function listAgentRequests(roomName: string): Promise<AgentApprovalRequest[]> {
  const response = await api.get<{ requests: AgentApprovalRequest[] }>(`${roomAgentBaseUrl(roomName)}/requests`)
  return response.data.requests
}

export async function approveAgentRequest(
  roomName: string,
  requestId: string,
  payload: ApproveAgentRequestPayload,
): Promise<AgentKey> {
  const label = payload.label ? payload.label.trim() : ''
  const response = await api.post<AgentKey>(
    `${roomAgentBaseUrl(roomName)}/requests/${encodeURIComponent(requestId)}/approve`,
    {
      ttl_seconds: payload.ttl_seconds,
      ...(label ? { label } : {}),
    },
  )
  return response.data
}

export async function denyAgentRequest(roomName: string, requestId: string): Promise<void> {
  await api.post(`${roomAgentBaseUrl(roomName)}/requests/${encodeURIComponent(requestId)}/deny`)
}

export async function listAgentKeys(roomName: string): Promise<AgentKey[]> {
  const response = await api.get<{ keys: AgentKey[] }>(`${roomAgentBaseUrl(roomName)}/keys`)
  return response.data.keys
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
