import type { Config } from 'tailwindcss';

export default {
  content: ['./index.html', './src/**/*.{js,ts,jsx,tsx}'],
  darkMode: 'class',
  theme: {
    extend: {
      colors: {
        bg: {
          primary: '#06080D',
          secondary: '#0A0E17',
          tertiary: '#0F1419',
          elevated: '#141B24',
          card: '#0D1117',
          'card-hover': '#161B22',
        },
        accent: {
          primary: '#00D4FF',
          secondary: '#7B61FF',
          tertiary: '#00FFA3',
        },
        neon: {
          blue: '#00D4FF',
          purple: '#7B61FF',
          green: '#00FFA3',
          pink: '#FF006E',
          orange: '#FF9500',
          yellow: '#FFEA00',
        },
        success: {
          DEFAULT: '#00FFA3',
          soft: 'rgba(0, 255, 163, 0.15)',
        },
        warning: {
          DEFAULT: '#FFB800',
          soft: 'rgba(255, 184, 0, 0.15)',
        },
        error: {
          DEFAULT: '#FF3B5C',
          soft: 'rgba(255, 59, 92, 0.15)',
        },
        border: {
          DEFAULT: '#21262D',
          muted: '#161B22',
          accent: '#00D4FF',
        },
        chain: {
          ton: '#0088CC',
          bsc: '#F0B90B',
          arbitrum: '#28A0F0',
          sonic: '#7B61FF',
        },
      },
      fontFamily: {
        sans: ['Inter var', 'Inter', 'system-ui', 'sans-serif'],
        mono: ['JetBrains Mono', 'monospace'],
        display: ['Space Grotesk', 'sans-serif'],
      },
      backgroundImage: {
        'gradient-hero': 'linear-gradient(135deg, #00D4FF 0%, #7B61FF 50%, #FF006E 100%)',
        'gradient-card': 'linear-gradient(180deg, rgba(0, 212, 255, 0.05) 0%, rgba(123, 97, 255, 0.02) 100%)',
        'gradient-button': 'linear-gradient(135deg, #00D4FF 0%, #7B61FF 100%)',
        'gradient-success': 'linear-gradient(135deg, #00FFA3 0%, #00D4FF 100%)',
        'gradient-profit': 'linear-gradient(135deg, #00FFA3 0%, #00FF6A 100%)',
        'gradient-loss': 'linear-gradient(135deg, #FF3B5C 0%, #FF006E 100%)',
        'gradient-mesh': `
          radial-gradient(at 20% 20%, rgba(0, 212, 255, 0.15) 0%, transparent 50%),
          radial-gradient(at 80% 80%, rgba(123, 97, 255, 0.1) 0%, transparent 50%),
          radial-gradient(at 50% 50%, rgba(255, 0, 110, 0.05) 0%, transparent 50%)
        `,
      },
      boxShadow: {
        'glow-sm': '0 0 10px rgba(0, 212, 255, 0.3)',
        'glow-md': '0 0 20px rgba(0, 212, 255, 0.4), 0 0 40px rgba(0, 212, 255, 0.2)',
        'glow-lg': '0 0 30px rgba(0, 212, 255, 0.5), 0 0 60px rgba(0, 212, 255, 0.3)',
        'glow-green': '0 0 20px rgba(0, 255, 163, 0.4)',
        'glow-purple': '0 0 20px rgba(123, 97, 255, 0.4)',
        'glow-pink': '0 0 20px rgba(255, 0, 110, 0.4)',
        card: '0 0 0 1px rgba(0, 212, 255, 0.1), 0 8px 32px rgba(0, 0, 0, 0.4)',
        'card-hover': '0 0 0 1px rgba(0, 212, 255, 0.2), 0 8px 32px rgba(0, 0, 0, 0.4), 0 0 20px rgba(0, 212, 255, 0.1)',
      },
      animation: {
        'fade-in': 'fadeIn 0.3s ease-out',
        'slide-up': 'slideUp 0.4s ease-out',
        'slide-down': 'slideDown 0.3s ease-out',
        'scale-in': 'scaleIn 0.2s ease-out',
        'pulse-slow': 'pulse 3s cubic-bezier(0.4, 0, 0.6, 1) infinite',
        'pulse-glow': 'pulseGlow 2s ease-in-out infinite',
        shimmer: 'shimmer 1.5s infinite',
        'spin-slow': 'spin 2s linear infinite',
        float: 'float 3s ease-in-out infinite',
        'flow-dot': 'flowDot 2s linear infinite',
        'flow-dot-delayed': 'flowDot 2s linear 0.7s infinite',
        'glow-pulse': 'glowPulse 3s ease-in-out infinite',
        'slide-in-right': 'slideInRight 0.5s ease-out',
      },
      keyframes: {
        fadeIn: {
          '0%': { opacity: '0' },
          '100%': { opacity: '1' },
        },
        slideUp: {
          '0%': { transform: 'translateY(20px)', opacity: '0' },
          '100%': { transform: 'translateY(0)', opacity: '1' },
        },
        slideDown: {
          '0%': { transform: 'translateY(-10px)', opacity: '0' },
          '100%': { transform: 'translateY(0)', opacity: '1' },
        },
        scaleIn: {
          '0%': { transform: 'scale(0.95)', opacity: '0' },
          '100%': { transform: 'scale(1)', opacity: '1' },
        },
        pulseGlow: {
          '0%, 100%': { boxShadow: '0 0 5px rgba(0, 212, 255, 0.5)' },
          '50%': { boxShadow: '0 0 20px rgba(0, 212, 255, 0.8), 0 0 30px rgba(0, 212, 255, 0.4)' },
        },
        shimmer: {
          '0%': { backgroundPosition: '-200% 0' },
          '100%': { backgroundPosition: '200% 0' },
        },
        float: {
          '0%, 100%': { transform: 'translateY(0)' },
          '50%': { transform: 'translateY(-10px)' },
        },
        flowDot: {
          '0%': { left: '0%', opacity: '0' },
          '10%': { opacity: '1' },
          '90%': { opacity: '1' },
          '100%': { left: '100%', opacity: '0' },
        },
        glowPulse: {
          '0%, 100%': { opacity: '0.4', transform: 'scale(1)' },
          '50%': { opacity: '0.8', transform: 'scale(1.05)' },
        },
        slideInRight: {
          '0%': { transform: 'translateX(20px)', opacity: '0' },
          '100%': { transform: 'translateX(0)', opacity: '1' },
        },
      },
      backdropBlur: {
        xs: '2px',
      },
      borderRadius: {
        '2xl': '16px',
        '3xl': '24px',
      },
    },
  },
  plugins: [
    require('@tailwindcss/forms'),
    require('@tailwindcss/typography'),
  ],
} satisfies Config;
