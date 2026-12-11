import { Outlet } from 'react-router-dom';
import { Toaster } from 'react-hot-toast';

export function RootLayout() {
  return (
    <>
      <Outlet />
      <Toaster
        position="top-right"
        toastOptions={{
          duration: 4000,
          style: {
            background: '#0D1117',
            color: '#fff',
            border: '1px solid #21262D',
            borderRadius: '12px',
            padding: '12px 16px',
          },
          success: {
            iconTheme: {
              primary: '#00FFA3',
              secondary: '#0D1117',
            },
          },
          error: {
            iconTheme: {
              primary: '#FF3B5C',
              secondary: '#0D1117',
            },
          },
        }}
      />
    </>
  );
}
