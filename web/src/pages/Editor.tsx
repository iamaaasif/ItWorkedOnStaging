import { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands'
import { HighlightStyle, StreamLanguage, bracketMatching, indentOnInput, syntaxHighlighting } from '@codemirror/language'
import { highlightSelectionMatches, search, searchKeymap } from '@codemirror/search'
import { EditorState, type Extension } from '@codemirror/state'
import { EditorView, drawSelection, highlightActiveLine, keymap, lineNumbers } from '@codemirror/view'
import { tags as t } from '@lezer/highlight'
import { useEffect, useRef } from 'react'

/** Loads only the one language that a file needs. */
async function language(path: string): Promise<Extension> {
  const name = path.split('/').at(-1)!.toLowerCase(), ext = name.split('.').at(-1)!
  const legacy = async (m: Promise<any>, k: string) => StreamLanguage.define((await m)[k])
  if (/^\.env/.test(name) || ['ini', 'conf', 'properties', 'htaccess', 'npmrc'].includes(ext) && !/nginx/.test(path)) return legacy(import('@codemirror/legacy-modes/mode/properties'), 'properties')
  if (/nginx/.test(path)) return legacy(import('@codemirror/legacy-modes/mode/nginx'), 'nginx')
  if (name === 'dockerfile') return legacy(import('@codemirror/legacy-modes/mode/dockerfile'), 'dockerFile')
  switch (ext) {
    case 'js': case 'mjs': case 'cjs': case 'jsx': return (await import('@codemirror/lang-javascript')).javascript({ jsx: true })
    case 'ts': case 'mts': case 'cts': return (await import('@codemirror/lang-javascript')).javascript({ typescript: true })
    case 'tsx': return (await import('@codemirror/lang-javascript')).javascript({ jsx: true, typescript: true })
    case 'php': case 'phtml': case 'inc': return (await import('@codemirror/lang-php')).php()
    case 'json': case 'map': case 'lock': return (await import('@codemirror/lang-json')).json()
    case 'css': case 'scss': case 'less': return (await import('@codemirror/lang-css')).css()
    case 'html': case 'htm': case 'vue': case 'twig': return (await import('@codemirror/lang-html')).html()
    case 'md': case 'mdx': return (await import('@codemirror/lang-markdown')).markdown()
    case 'py': return (await import('@codemirror/lang-python')).python()
    case 'yml': case 'yaml': return (await import('@codemirror/lang-yaml')).yaml()
    case 'xml': case 'svg': return (await import('@codemirror/lang-xml')).xml()
    case 'sql': return (await import('@codemirror/lang-sql')).sql()
    case 'sh': case 'bash': return legacy(import('@codemirror/legacy-modes/mode/shell'), 'shell')
    case 'toml': return legacy(import('@codemirror/legacy-modes/mode/toml'), 'toml')
    case 'rb': return legacy(import('@codemirror/legacy-modes/mode/ruby'), 'ruby')
  }
  return []
}

const colors = HighlightStyle.define([
  { tag: [t.keyword, t.modifier, t.operatorKeyword, t.tagName], color: 'var(--ac)' },
  { tag: [t.string, t.special(t.string), t.regexp, t.attributeValue], color: 'var(--ok)' },
  { tag: [t.number, t.bool, t.null, t.atom, t.constant(t.variableName)], color: 'var(--wa)' },
  { tag: [t.comment, t.meta, t.processingInstruction], color: 'var(--mu)', fontStyle: 'italic' },
  { tag: [t.propertyName, t.attributeName, t.definition(t.variableName), t.function(t.variableName)], color: 'color-mix(in srgb, var(--ac) 55%, var(--fg))' },
  { tag: t.heading, fontWeight: '700' }, { tag: t.link, color: 'var(--ac)' }, { tag: t.invalid, color: 'var(--er)' },
])
const look = EditorView.theme({
  '&': { background: 'var(--bg)', color: 'var(--fg)', fontSize: '12px', height: '560px' },
  '.cm-scroller': { fontFamily: 'var(--mono)', lineHeight: '1.6' },
  '.cm-content': { caretColor: 'var(--fg)' }, '.cm-cursor': { borderLeftColor: 'var(--fg)' },
  '.cm-gutters': { background: 'var(--bg)', color: 'var(--mu)', borderRight: '1px solid var(--bd)' },
  '.cm-activeLine, .cm-activeLineGutter': { background: 'color-mix(in srgb, var(--acb) 45%, transparent)' },
  '&.cm-focused .cm-selectionBackground, .cm-selectionBackground, .cm-content ::selection': { background: 'color-mix(in srgb, var(--ac) 35%, transparent) !important' },
  '.cm-panels': { background: 'var(--pn2)', color: 'var(--fg)', borderColor: 'var(--bd)' },
  '.cm-textfield': { background: 'var(--bg)', color: 'var(--fg)', border: '1px solid var(--bd)' }, '.cm-button': { background: 'var(--pn)', color: 'var(--fg)', border: '1px solid var(--bd)' },
  '.cm-searchMatch': { background: 'color-mix(in srgb, var(--wa) 35%, transparent)' },
})

export default function Editor({ path, text, onChange, short }: { path: string; text: string; onChange?: (t: string) => void; short?: boolean }) {
  const box = useRef<HTMLDivElement>(null)
  const change = useRef(onChange)
  change.current = onChange
  const edit = !!onChange
  useEffect(() => {
    let view: EditorView | null = null, gone = false
    language(path).catch(() => []).then((lang) => {
      if (gone) return
      view = new EditorView({
        parent: box.current!,
        state: EditorState.create({
          doc: text,
          extensions: [
            lineNumbers(), history(), drawSelection(), bracketMatching(), indentOnInput(), search({ top: true }), highlightSelectionMatches(),
            keymap.of([...defaultKeymap, ...historyKeymap, ...searchKeymap, ...(edit ? [indentWithTab] : [])]), lang, syntaxHighlighting(colors),
            short ? EditorView.theme({ '&': { height: '150px' } }) : [], look, // the first one wins
            EditorView.contentAttributes.of({ 'aria-label': `Contents of ${path}` }),
            edit ? [highlightActiveLine(), EditorView.updateListener.of((u) => { if (u.docChanged) change.current?.(u.state.doc.toString()) })] : [EditorState.readOnly.of(true)],
          ],
        }),
      })
      if (edit && !short) view.focus()
    })
    return () => { gone = true; view?.destroy() }
  }, [path, edit]) // the text is only the start; typing must not rebuild it
  return <div ref={box} style={{ minHeight: short ? 150 : 560, background: 'var(--bg)' }} />
}
