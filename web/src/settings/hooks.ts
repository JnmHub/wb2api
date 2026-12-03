import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { get, patch, type SettingsView } from '../api'

export function useSettings() {
  return useQuery({
    queryKey: ['settings'],
    queryFn: () => get<SettingsView>('/api/v2/settings'),
    staleTime: 15_000,
  })
}

/** PATCH /settings with a partial body; the answer is the fresh snapshot. */
export function useSaveSettings() {
  const qc = useQueryClient()
  return useMutation({
    mutationFn: (body: Record<string, unknown>) => patch<SettingsView>('/api/v2/settings', body),
    onSuccess: (s) => qc.setQueryData(['settings'], s),
  })
}
