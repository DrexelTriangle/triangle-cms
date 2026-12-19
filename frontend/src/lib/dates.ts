const pad = (n: number) => String(n).padStart(2, "0")

const parseDate = (value?: string | null): Date | null => {
  if (!value) return null
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? null : date
}

// "Oct 16, 2026". Missing or unreadable dates show as `empty`.
export function formatDate(value?: string | null, empty = "—"): string {
  return (
    parseDate(value)?.toLocaleDateString("en-US", { month: "short", day: "numeric", year: "numeric" }) ?? empty
  )
}

// "Oct 16, 2026, 9:00 AM"
export function formatDateTime(value?: string | null, empty = "—"): string {
  return (
    parseDate(value)?.toLocaleString("en-US", {
      month: "short",
      day: "numeric",
      year: "numeric",
      hour: "numeric",
      minute: "2-digit",
    }) ?? empty
  )
}

export function isFutureDate(value?: string): boolean {
  const date = parseDate(value)
  return date !== null && date.getTime() > Date.now()
}

// The API speaks RFC3339 instants; DateTimeField speaks local wall time,
// "YYYY-MM-DDTHH:mm", with no zone. These are the two directions between them.

// Built from the local getters rather than by slicing toISOString(), which is
// UTC and would shift the time shown by the viewer's offset.
export function isoToLocalInput(value?: string): string {
  const date = parseDate(value)
  if (!date) return ""
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`
}

// UTC without milliseconds, the spelling the server stores, so a value
// round-trips without making the editor look dirty. A zoneless date-time
// string is parsed as local time, which is the point: the browser is the only
// side that knows which zone the editor picked the time in.
export function localInputToISO(value: string): string {
  return parseDate(value)?.toISOString().replace(/\.\d{3}Z$/, "Z") ?? ""
}

// The time a new footer schedule starts at: tomorrow, 09:00 local. Something
// has to be filled in for the field to appear, and "tomorrow morning" is a
// plausible launch that is obviously a placeholder; "now" would read as
// already live.
export function defaultVisibleFrom(now = new Date()): string {
  const next = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1, 9, 0)
  return next.toISOString().replace(/\.\d{3}Z$/, "Z")
}
