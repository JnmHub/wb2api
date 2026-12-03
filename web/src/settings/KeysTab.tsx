import type { SettingsView } from '../api'
import { KeysSection } from './KeysSection'

export default function KeysTab({ s }: { s: SettingsView }) {
  return <KeysSection s={s} />
}
