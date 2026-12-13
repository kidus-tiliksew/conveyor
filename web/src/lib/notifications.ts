// Notification preferences: one global set per person that says which
// workspace events Conveyor emails about, and how
// (req-operator-notifications REQ-1, REQ-4; component-operator-notifications,
// Public surfaces). The set is the same in every workspace, so its cache key
// carries no workspace. The requests live in api.ts with the rest of the
// contract layer (component-web-dashboard invariant 9).

export {
  fetchNotificationPreferences,
  fetchTaskSubscription,
  NotificationPreferencesError,
  saveNotificationPreferences,
  setTaskSubscription,
  TaskSubscriptionError,
} from './api'

/**
 * The six categories in display order, Forum last
 * (component-operator-notifications, Public surfaces). The types and the
 * runtime check of every answer share this one list.
 */
export const notificationCategoryKeys = [
  'approvals',
  'failures',
  'proposals',
  'feedback',
  'completions',
  'forum',
] as const
export type NotificationCategory = (typeof notificationCategoryKeys)[number]

export const notificationModes = ['off', 'immediate', 'digest'] as const
export type NotificationMode = (typeof notificationModes)[number]

export const notificationTaskScopes = ['all', 'subscribed'] as const
export type NotificationTaskScope = (typeof notificationTaskScopes)[number]

export const notificationDigestCadences = ['hourly', 'daily'] as const
export type NotificationDigestCadence = (typeof notificationDigestCadences)[number]

/** The last digest hour. The first is 0. */
export const maxDigestUTCHour = 23

export type NotificationCategories = Record<NotificationCategory, NotificationMode>

export interface NotificationDigest {
  cadence: NotificationDigestCadence
  /** The UTC hour of a daily digest. The server stores it for hourly too. */
  utc_hour: number
}

/** One workspace the person can view now, with its effective category modes. */
export interface NotificationWorkspace {
  id: string
  name: string
  role: string
  effective_categories: NotificationCategories
}

/** The GET answer and the PUT answer. */
export interface NotificationPreferences {
  /** 0 before the first save. */
  version: number
  saved: boolean
  mail_configured: boolean
  categories: NotificationCategories
  default_task_scope: NotificationTaskScope
  digest: NotificationDigest
  /** Workspace ID to scope. No key means the workspace uses the default. */
  workspace_task_scopes: Record<string, NotificationTaskScope>
  workspaces: NotificationWorkspace[]
  /** RFC 3339 UTC, or null before the first save. */
  updated_at: string | null
}

/** The whole writable set that a PUT replaces. */
export interface NotificationPreferencesUpdate {
  categories: NotificationCategories
  default_task_scope: NotificationTaskScope
  digest: NotificationDigest
  workspace_task_scopes: Record<string, NotificationTaskScope>
}

/** The person-scoped cache key: the set is the same in every workspace. */
export function notificationPreferencesQueryKey() {
  return ['notification-preferences'] as const
}

/** The state a person can set on one task. */
export type TaskSubscriptionState = 'subscribed' | 'unsubscribed'

/**
 * The GET and PUT /v1/tasks/{id}/subscription answer
 * (req-operator-notifications AC-4.3, AC-5.1; component-operator-notifications,
 * Public surfaces). `state` is null when the person holds no explicit row.
 * `subscribed` is the server's answer: a null state under the `all` scope is
 * subscribed, so the page never derives it from `state` alone.
 */
export interface TaskSubscription {
  task_id: string
  state: TaskSubscriptionState | null
  effective_scope: NotificationTaskScope
  subscribed: boolean
}

/**
 * The cache key of one person's subscription on one task. It is separate
 * from the person-scoped preferences key, and it carries the workspace and the
 * task so a write never lands on another task's entry.
 */
export function taskSubscriptionQueryKey(workspace: string, taskId: string) {
  return ['task-subscription', workspace, taskId] as const
}
