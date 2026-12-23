import { render } from "@testing-library/react"
import { MemoryRouter } from "react-router-dom"
import { beforeEach, describe, expect, it, vi } from "vitest"

import CommentsView from "./commentsView"

const apiFetch = vi.hoisted(() => vi.fn())
vi.mock("../hooks/useApiFetch", () => ({ useApiFetch: () => apiFetch }))

// Renders the page with one comment between two markers and returns the markup
// shown between them.
async function preview(content: string) {
  apiFetch.mockResolvedValue(
    new Response(
      JSON.stringify({
        comments: [
          {
            id: 1,
            article_id: 1,
            article_title: "Story",
            article_slug: "story",
            parent_id: 0,
            author_name: "Reader",
            content: `[start]${content}[end]`,
            status: "approved",
            type: "comment",
          },
        ],
      }),
    ),
  )
  const { container } = render(
    <MemoryRouter>
      <CommentsView />
    </MemoryRouter>,
  )
  return vi.waitFor(() => {
    const shown = /\[start\]([^]*)\[end\]/.exec(container.innerHTML)
    if (!shown) throw new Error("comment not shown yet")
    return shown[1]
  })
}

describe("comment preview markup", () => {
  beforeEach(() => apiFetch.mockReset())

  it.each([
    ["top level", `<img src="data:," alt="x">text`, "text"],
    ["inside an unsupported element", `<div><img src="data:," alt="x">text</div>`, "text"],
    ["two levels down", `<div><section><img src="data:," alt="x">text</section></div>`, "text"],
    ["inside a supported element", `<p><span><img src="data:," alt="x">text</span></p>`, "<p>text</p>"],
    ["around a supported element", `<div><p><span>text</span></p></div>`, "<p>text</p>"],
  ])("unwraps unsupported elements: %s", async (_name, content, expected) => {
    expect(await preview(content)).toBe(expected)
  })

  it.each([
    ["top level", `<p onclick="void 0" class="x" style="color:red">text</p>`],
    ["nested", `<div><p onclick="void 0" class="x" style="color:red">text</p></div>`],
    ["doubly nested", `<div><section><p onclick="void 0" class="x">text</p></section></div>`],
  ])("drops extra attributes: %s", async (_name, content) => {
    expect(await preview(content)).toBe("<p>text</p>")
  })

  it.each([
    ["top level", `<a href="javascript:void(0)">text</a>`],
    ["nested", `<div><a href="javascript:void(0)">text</a></div>`],
    ["mixed case with a leading space", `<div><a href=" JavaScript:void(0)">text</a></div>`],
  ])("keeps only web and mail addresses on links: %s", async (_name, content) => {
    expect(await preview(content)).toBe(`<a target="_blank" rel="noreferrer noopener">text</a>`)
  })

  it.each(["https://example.com/", "http://example.com/", "mailto:a@example.com"])(
    "keeps a nested link to %s",
    async (href) => {
      expect(await preview(`<div><a href="${href}" class="x">text</a></div>`)).toBe(
        `<a href="${href}" target="_blank" rel="noreferrer noopener">text</a>`,
      )
    },
  )

  const formatting =
    "<p><strong>a</strong><b>b</b><em>c</em><i>d</i><br></p><ul><li>e</li></ul><ol><li>f</li></ol>" +
    "<blockquote>g</blockquote><pre><code>h</code></pre>"

  it.each([
    ["top level", formatting],
    ["nested", `<div>${formatting}</div>`],
  ])("keeps supported formatting: %s", async (_name, content) => {
    expect(await preview(content)).toBe(formatting)
  })
})
