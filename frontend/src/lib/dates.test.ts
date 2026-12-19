import { describe, expect, it } from "vitest"

import { defaultVisibleFrom, formatDate, formatDateTime, isoToLocalInput, localInputToISO } from "./dates"

// Expected values are built with the local Date constructor, so these hold in
// whatever zone the suite runs in rather than only in the author's.
const utcSeconds = (date: Date) => date.toISOString().replace(/\.\d{3}Z$/, "Z")

describe("date input conversion", () => {
  it("turns a local wall time into the UTC RFC3339 the server stores", () => {
    expect(localInputToISO("2026-10-10T09:00")).toBe(utcSeconds(new Date(2026, 9, 10, 9, 0)))
    expect(localInputToISO("2026-10-10T09:00")).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:00Z$/)
  })

  it("shows an RFC3339 instant as the viewer's local wall time", () => {
    const instant = new Date(2026, 9, 10, 9, 30)
    expect(isoToLocalInput(instant.toISOString())).toBe("2026-10-10T09:30")
  })

  it("round-trips without drifting by the viewer's UTC offset", () => {
    const stored = utcSeconds(new Date(2026, 0, 5, 18, 45))
    expect(localInputToISO(isoToLocalInput(stored))).toBe(stored)
  })

  it("treats blank or unreadable values as unscheduled", () => {
    expect(isoToLocalInput(undefined)).toBe("")
    expect(isoToLocalInput("")).toBe("")
    expect(isoToLocalInput("soon")).toBe("")
    expect(localInputToISO("")).toBe("")
    expect(localInputToISO("not a date")).toBe("")
  })

  it("starts a new footer schedule at 9am tomorrow", () => {
    const now = new Date(2026, 9, 7, 22, 15)
    expect(defaultVisibleFrom(now)).toBe(utcSeconds(new Date(2026, 9, 8, 9, 0)))
  })
})

describe("date display", () => {
  it("formats a date with and without its time", () => {
    const instant = new Date(2026, 9, 16, 9, 5).toISOString()
    expect(formatDate(instant)).toBe("Oct 16, 2026")
    expect(formatDateTime(instant)).toMatch(/^Oct 16, 2026, 9:05\sAM$/)
  })

  it("shows the placeholder for missing or unreadable dates", () => {
    for (const value of [undefined, null, "", "soon"]) {
      expect(formatDate(value)).toBe("—")
      expect(formatDateTime(value)).toBe("—")
      expect(formatDate(value, "")).toBe("")
    }
  })
})
