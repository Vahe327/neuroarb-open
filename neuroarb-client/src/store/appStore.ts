import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import i18n from '@/lib/i18n';
import type { Language } from '@/lib/i18n/types';
import { LANGUAGE_STORAGE_KEY } from '@/lib/i18n/types';
import type { SystemStatus, ScannerStatus } from '@/types';

interface AppState {
  sidebarCollapsed: boolean;
  mobileSidebarOpen: boolean;
  systemStatus: SystemStatus | null;
  scannerStatus: ScannerStatus | null;
  wsConnected: boolean;
  language: Language;

  toggleSidebar: () => void;
  setSidebarCollapsed: (collapsed: boolean) => void;
  setMobileSidebarOpen: (open: boolean) => void;
  setSystemStatus: (status: SystemStatus) => void;
  setScannerStatus: (status: ScannerStatus) => void;
  setWsConnected: (connected: boolean) => void;
  setLanguage: (lang: Language) => void;
}

const getInitialLanguage = (): Language => {
  if (typeof window !== 'undefined') {
    const saved = localStorage.getItem(LANGUAGE_STORAGE_KEY);
    if (saved === 'en' || saved === 'ru') {
      return saved;
    }
  }
  return 'en';
};

export const useAppStore = create<AppState>()(
  persist(
    (set) => ({
      sidebarCollapsed: false,
      mobileSidebarOpen: false,
      systemStatus: null,
      scannerStatus: null,
      wsConnected: false,
      language: getInitialLanguage(),

      toggleSidebar: () => set((s) => ({ sidebarCollapsed: !s.sidebarCollapsed })),
      setSidebarCollapsed: (collapsed) => set({ sidebarCollapsed: collapsed }),
      setMobileSidebarOpen: (open) => set({ mobileSidebarOpen: open }),
      setSystemStatus: (status) => set({ systemStatus: status }),
      setScannerStatus: (status) => set({ scannerStatus: status }),
      setWsConnected: (connected) => set({ wsConnected: connected }),
      setLanguage: (lang) => {
        i18n.changeLanguage(lang);
        localStorage.setItem(LANGUAGE_STORAGE_KEY, lang);
        set({ language: lang });
      },
    }),
    {
      name: 'neuroarb-app',
      partialize: (state) => ({
        sidebarCollapsed: state.sidebarCollapsed,
        language: state.language,
      }),
    }
  )
);
