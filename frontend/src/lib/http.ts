// The API reports failures as {"error": "..."}. A proxy or a crash may answer
// with something else entirely, which is what the fallback is for.
export async function readErrorMessage(response: Response, fallback: string): Promise<string> {
  try {
    const body = (await response.json()) as { error?: string }
    return body.error?.trim() || fallback
  } catch {
    return fallback
  }
}
