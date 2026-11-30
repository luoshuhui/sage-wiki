import { useState, useEffect, useRef } from 'preact/hooks';
import { Sidebar } from './components/Sidebar';
import { ArticleView } from './components/ArticleView';
import { GraphView } from './components/GraphView';
import { connectHotReload } from './lib/hotreload';
import './style.css';

const SIDEBAR_WIDTH_KEY = 'sage-wiki-sidebar-width';
const DEFAULT_SIDEBAR_WIDTH = 288;
const MIN_SIDEBAR_WIDTH = 220;
const MAX_SIDEBAR_WIDTH = 720;

function clampSidebarWidth(width: number): number {
  const viewportMax = typeof window !== 'undefined'
    ? Math.max(MIN_SIDEBAR_WIDTH, Math.floor(window.innerWidth * 0.6))
    : MAX_SIDEBAR_WIDTH;
  const maxWidth = Math.min(MAX_SIDEBAR_WIDTH, viewportMax);
  return Math.max(MIN_SIDEBAR_WIDTH, Math.min(maxWidth, Math.round(width)));
}

function getInitialSidebarWidth(): number {
  const raw = localStorage.getItem(SIDEBAR_WIDTH_KEY);
  const parsed = raw ? Number(raw) : NaN;
  if (Number.isFinite(parsed) && parsed > 0) {
    return clampSidebarWidth(parsed);
  }
  return clampSidebarWidth(DEFAULT_SIDEBAR_WIDTH);
}

function getInitialTheme(): 'light' | 'dark' {
  const stored = localStorage.getItem('sage-wiki-theme');
  if (stored === 'dark' || stored === 'light') return stored;
  return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
}

export function App() {
  const [currentPath, setCurrentPath] = useState<string | null>(() => {
    const urlPath = window.location.pathname.replace('/wiki/', '');
    if (urlPath && urlPath !== '/' && !urlPath.startsWith('/')) {
      return urlPath + '.md';
    }
    return null;
  });
  const [sidebarOpen, setSidebarOpen] = useState(true);
  const [sidebarWidth, setSidebarWidth] = useState<number>(getInitialSidebarWidth);
  const [resizing, setResizing] = useState(false);
  const [theme, setTheme] = useState<'light' | 'dark'>(getInitialTheme);
  const [reloadKey, setReloadKey] = useState(0);
  const searchRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    const onResize = () => setSidebarWidth(w => clampSidebarWidth(w));
    window.addEventListener('resize', onResize);
    return () => window.removeEventListener('resize', onResize);
  }, []);

  const startResize = (e: PointerEvent) => {
    e.preventDefault();
    const startX = e.clientX;
    const startWidth = sidebarWidth;
    let latestWidth = startWidth;
    setResizing(true);
    document.body.style.cursor = 'col-resize';

    const onMove = (ev: PointerEvent) => {
      latestWidth = clampSidebarWidth(startWidth + (ev.clientX - startX));
      setSidebarWidth(latestWidth);
    };
    const onUp = () => {
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onUp);
      window.removeEventListener('pointercancel', onUp);
      document.body.style.cursor = '';
      setResizing(false);
      localStorage.setItem(SIDEBAR_WIDTH_KEY, String(latestWidth));
    };

    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onUp);
    window.addEventListener('pointercancel', onUp);
  };

  const resetSidebarWidth = () => {
    const w = clampSidebarWidth(DEFAULT_SIDEBAR_WIDTH);
    setSidebarWidth(w);
    localStorage.setItem(SIDEBAR_WIDTH_KEY, String(w));
  };

  // Apply dark class to <html>
  useEffect(() => {
    document.documentElement.classList.toggle('dark', theme === 'dark');
    localStorage.setItem('sage-wiki-theme', theme);
  }, [theme]);

  const toggleTheme = () => setTheme(t => t === 'dark' ? 'light' : 'dark');

  const navigate = (path: string) => {
    setCurrentPath(path);
    window.history.pushState({}, '', `/wiki/${path.replace('.md', '')}`);
  };

  // Handle browser back/forward
  useEffect(() => {
    const onPopState = () => {
      const path = window.location.pathname.replace('/wiki/', '') + '.md';
      if (path !== '.md') setCurrentPath(path);
      else setCurrentPath(null);
    };
    window.addEventListener('popstate', onPopState);
    return () => window.removeEventListener('popstate', onPopState);
  }, []);

  // Hot reload: bump reloadKey to force re-fetch in children
  useEffect(() => {
    return connectHotReload(() => {
      setReloadKey(k => k + 1);
    });
  }, []);

  // Keyboard shortcuts
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      // Ignore when typing in an input/textarea
      const tag = (e.target as HTMLElement).tagName;
      if (tag === 'INPUT' || tag === 'TEXTAREA') return;

      if (e.key === '/') {
        e.preventDefault();
        searchRef.current?.focus();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);

  return (
    <div class={`flex h-screen overflow-hidden bg-white dark:bg-gray-900 text-gray-900 dark:text-gray-100 ${resizing ? 'select-none' : ''}`}>
      {/* Mobile menu button */}
      <button
        onClick={() => setSidebarOpen(!sidebarOpen)}
        class="lg:hidden fixed top-4 left-4 z-50 p-2 rounded-md bg-white dark:bg-gray-800 shadow"
      >
        {sidebarOpen ? '✕' : '☰'}
      </button>

      {/* Resizable sidebar */}
      <div
        class={`${sidebarOpen ? 'flex' : 'hidden'} lg:flex relative shrink-0 h-full`}
        style={{ width: `${sidebarWidth}px` }}
      >
        <Sidebar onNavigate={navigate} onHome={() => { setCurrentPath(null); window.history.pushState({}, '', '/wiki/'); }} currentPath={currentPath || undefined} theme={theme} onToggleTheme={toggleTheme} reloadKey={reloadKey} searchRef={searchRef} />
        <div
          role="separator"
          aria-orientation="vertical"
          aria-label="调整侧边栏宽度"
          title="拖动调整侧边栏宽度，双击恢复默认"
          onPointerDown={startResize}
          onDblClick={resetSidebarWidth}
          class="group absolute top-0 -right-1 w-2 h-full z-20 cursor-col-resize flex justify-center touch-none"
        >
          <span
            class={`w-0.5 h-full transition-colors ${
              resizing
                ? 'bg-blue-500'
                : 'bg-transparent group-hover:bg-blue-400 dark:group-hover:bg-blue-500'
            }`}
          />
        </div>
      </div>

      {/* Main content */}
      <main class="flex-1 min-w-0 min-h-0 flex">
        {currentPath ? (
          <ArticleView path={currentPath} onNavigate={navigate} reloadKey={reloadKey} />
        ) : (
          <div class="flex-1 h-full">
            <GraphView onNavigate={navigate} />
          </div>
        )}
      </main>
    </div>
  );
}
