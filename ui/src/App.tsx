import { BrowserRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Pages } from './areas/routes';
import { ThemeProvider } from './components/ThemeProvider';
import Layout from './components/Layout';
import { ServerGate } from './components/ServerGate';
import { ServerProvider } from './components/ServerProvider';

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      refetchOnWindowFocus: false,
      retry: 1,
    },
  },
});

function App() {
  return (
    <ThemeProvider>
      <QueryClientProvider client={queryClient}>
        <BrowserRouter>
          <ServerProvider>
            <Layout>
              <ServerGate>
                <Pages />
              </ServerGate>
            </Layout>
          </ServerProvider>
        </BrowserRouter>
      </QueryClientProvider>
    </ThemeProvider>
  );
}

export default App;
