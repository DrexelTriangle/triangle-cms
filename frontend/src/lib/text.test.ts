import { expect, it } from "vitest"

import { initials, slugify } from "./text"

it("slugifies like the server", () => {
  expect(slugify("  Drexel's 10 Best: Food & Drink! ")).toBe("drexel-s-10-best-food-drink")
  expect(slugify("!!!")).toBe("")
})

it("takes up to two initials and never comes back empty", () => {
  expect(initials("Mary  Jane Watson")).toBe("MJ")
  expect(initials("cher")).toBe("C")
  expect(initials("  ")).toBe("?")
})
