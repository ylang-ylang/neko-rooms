/** Select the visible prompt first so manual copy remains available on HTTP LAN origins. */
export function selectPrompt(textarea: HTMLTextAreaElement): void {
  textarea.focus()
  textarea.select()
  textarea.setSelectionRange(0, textarea.value.length)
}

export async function copyPrompt(textarea: HTMLTextAreaElement): Promise<boolean> {
  selectPrompt(textarea)

  // Do this before any await: the re-copy button's user gesture must reach execCommand.
  // Unlike navigator.clipboard, this also works on ordinary HTTP origins.
  try {
    if (document.execCommand('copy')) return true
  } catch {
    // Some browsers have removed execCommand; try the modern API below.
  }

  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(textarea.value)
      return true
    }
  } catch {
    // Leave the textarea selected and tell the caller to offer manual copy.
  }
  return false
}

/**
 * Copy arbitrary text to the clipboard, preferring synchronous execCommand inside
 * the user gesture so ordinary HTTP LAN origins work without secure-context APIs.
 */
export async function copyText(text: string, container?: HTMLElement | null): Promise<boolean> {
  if (typeof document !== 'undefined' && typeof document.createElement === 'function') {
    const activeParent = typeof HTMLElement !== 'undefined' && document.activeElement instanceof HTMLElement
      ? document.activeElement.parentElement
      : null
    const host = container || activeParent || document.body
    if (host && typeof host.appendChild === 'function') {
      const textarea = document.createElement('textarea')
      textarea.value = text
      textarea.setAttribute('readonly', '')
      textarea.style.position = 'fixed'
      textarea.style.top = '0'
      textarea.style.left = '-9999px'
      textarea.style.opacity = '0'
      host.appendChild(textarea)
      try {
        textarea.focus()
        textarea.select()
        textarea.setSelectionRange(0, text.length)
        if (document.execCommand('copy')) {
          return true
        }
      } catch {
        // Fall through to modern clipboard API below.
      } finally {
        if (textarea.parentNode) {
          textarea.parentNode.removeChild(textarea)
        }
      }
    }
  }

  try {
    if (typeof navigator !== 'undefined' && navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    // Clipboard unavailable or denied.
  }
  return false
}
