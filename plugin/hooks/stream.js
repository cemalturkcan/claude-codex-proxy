export const astra = "gpt-6.3-astra"
const gateway = "http://127.0.0.1:18463/v1/messages"
const httpLimit = 4 * 1024 * 1024

export function openStream($, request, signal) {
  const body = JSON.stringify({ ...request, stream: true })
  if (body.length > httpLimit || new TextEncoder().encode(body).byteLength > httpLimit) {
    return $.process.spawn({
      argv: [
        "/usr/bin/curl", "-q", "-sS", "-N", "--noproxy", "*", "--fail-with-body",
        "-H", "Content-Type: application/json", "--data-binary", "@-", gateway
      ],
      input: body
    })
  }
  return $.http.stream(gateway, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    redirect: "manual",
    timeoutMs: 600_000,
    body
  }, { signal })
}

export async function* events(stream) {
  let pending = ""
  for await (const { stream: pipe, text } of stream) {
    if (pipe === "stderr") continue
    const lines = (pending + text).split("\n")
    pending = lines.pop()
    for (const line of lines) {
      if (line.startsWith("data:")) yield JSON.parse(line.slice(5))
    }
  }
}

export async function transportFailure(stream) {
  const result = await stream.result
  if ("code" in result) {
    if (result.code !== 0) return "Astra gateway request failed."
  } else if (!result.ok) {
    return `Astra gateway returned HTTP ${result.status}.`
  }
}
