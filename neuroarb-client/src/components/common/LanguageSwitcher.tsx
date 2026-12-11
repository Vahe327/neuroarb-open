import { useAppStore } from '@/store/appStore';
import { languages, type Language } from '@/lib/i18n/types';
import { Dropdown } from '@/components/ui/Dropdown';
import { Globe, Check } from 'lucide-react';

export function LanguageSwitcher() {
  const { language, setLanguage } = useAppStore();

  const currentLang = languages.find((l) => l.code === language);

  const items = languages.map((lang) => ({
    label: `${lang.flag} ${lang.nativeName}`,
    icon: language === lang.code ? <Check className="w-4 h-4 text-accent-primary" /> : <span className="w-4" />,
    onClick: () => setLanguage(lang.code as Language),
  }));

  return (
    <Dropdown
      trigger={
        <button className="flex items-center gap-2 px-3 py-2 rounded-lg hover:bg-bg-tertiary transition-colors">
          <Globe className="w-4 h-4 text-gray-400" />
          <span className="text-sm">{currentLang?.flag}</span>
          <span className="text-sm text-gray-400 hidden sm:inline">
            {currentLang?.nativeName}
          </span>
        </button>
      }
      items={items}
      align="right"
    />
  );
}

// Compact version for sidebar
export function LanguageSwitcherCompact() {
  const { language, setLanguage } = useAppStore();

  const currentLang = languages.find((l) => l.code === language);

  const items = languages.map((lang) => ({
    label: `${lang.flag} ${lang.nativeName}`,
    icon: language === lang.code ? <Check className="w-4 h-4 text-accent-primary" /> : <span className="w-4" />,
    onClick: () => setLanguage(lang.code as Language),
  }));

  return (
    <Dropdown
      trigger={
        <button className="flex items-center justify-center w-10 h-10 rounded-lg hover:bg-bg-tertiary transition-colors">
          <span className="text-lg">{currentLang?.flag}</span>
        </button>
      }
      items={items}
      align="left"
    />
  );
}
