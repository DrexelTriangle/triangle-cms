import { describe, expect, it } from "vitest"

import { readErrorMessage } from "./http"

describe("readErrorMessage", () => {
  it("returns the server's message", async () => {
    expect(await readErrorMessage(new Response('{"error":" slug is taken "}'), "fallback")).toBe("slug is taken")
  })

  it.each(["", "<html>502</html>", "null", "{}", '{"error":"  "}', '{"error":{"code":1}}'])(
    "falls back on %j",
    async (body) => {
      expect(await readErrorMessage(new Response(body), "fallback")).toBe("fallback")
    },
  )
})
