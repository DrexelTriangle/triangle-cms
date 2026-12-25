// Mirrors the server's canonical slug rules: lowercase, every run of other
// characters becomes one "-", none at either end.
export function slugify(value: string): string {
  return value.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "")
}

// Up to two letters for an avatar.
export function initials(name: string): string {
  const letters = name
    .trim()
    .split(/\s+/)
    .map((part) => part[0])
    .join("")
  return (letters || "?").slice(0, 2).toUpperCase()
}
