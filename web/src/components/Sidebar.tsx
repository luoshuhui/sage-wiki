import { useState, useEffect } from 'preact/hooks';
import type { Ref } from 'preact';
import { fetchTree, fetchSearch, fetchCompileStatus, type TreeData, type SearchHit, type CompileStatus } from '../lib/api';
import { authHeaders } from '../lib/token';

interface Props {
  onNavigate: (path: string) => void;
  onHome: () => void;
  currentPath?: string;
  theme: 'light' | 'dark';
  onToggleTheme: () => void;
  reloadKey?: number;
  searchRef?: Ref<HTMLInputElement>;
}

export function Sidebar({ onNavigate, onHome, currentPath, theme, onToggleTheme, reloadKey, searchRef }: Props) {
  const [tree, setTree] = useState<TreeData | null>(null);
  const [search, setSearch] = useState('');
  const [results, setResults] = useState<SearchHit[]>([]);
  const [expanded, setExpanded] = useState<Record<string, boolean>>({ concepts: true });
  const [compileStatus, setCompileStatus] = useState<CompileStatus | null>(null);

  useEffect(() => {
    fetchTree().then(setTree);
  }, [reloadKey]);

  useEffect(() => {
    let active = true;
    const loadStatus = () => {
      fetchCompileStatus()
        .then(s => { if (active) setCompileStatus(s); })
        .catch(() => {});
    };
    loadStatus();
    const timer = setInterval(loadStatus, 5000);

    const controller = new AbortController();
    fetch('/api/compile/progress', {
      headers: authHeaders(),
      signal: controller.signal,
    }).then(async (response) => {
      if (!response.ok || !response.body) return;
      const reader = response.body.getReader();
      const decoder = new TextDecoder();
      let buffer = '';
      let eventType = '';
      while (active) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        const lines = buffer.split('\n');
        buffer = lines.pop() || '';
        for (const line of lines) {
          if (line.startsWith('event: ')) {
            eventType = line.slice(7).trim();
          } else if (line.startsWith('data: ')) {
            const raw = line.slice(6);
            try {
              const ev = JSON.parse(raw);
              if (eventType === 'phase') {
                setCompileStatus(prev => prev ? {
                  ...prev,
                  phase: ev.Phase || '',
                  current_item: '',
                  phase_done: 0,
                  phase_total: ev.Total || 0,
                  phase_errors: ev.Errors || 0,
                } : prev);
              } else if (eventType === 'item') {
                setCompileStatus(prev => prev ? {
                  ...prev,
                  phase: ev.Phase || prev.phase,
                  current_item: ev.Item || prev.current_item,
                  phase_done: ev.Status === 'done' ? (ev.Done ?? prev.phase_done) : prev.phase_done,
                  phase_total: ev.Total ?? prev.phase_total,
                  phase_errors: ev.Errors ?? prev.phase_errors,
                } : prev);
                if (ev.Status === 'done') loadStatus();
              } else if (eventType === 'error') {
                setCompileStatus(prev => prev ? {
                  ...prev,
                  phase_done: ev.Done ?? prev.phase_done,
                  phase_total: ev.Total ?? prev.phase_total,
                  phase_errors: ev.Errors ?? prev.phase_errors,
                } : prev);
              } else if (eventType === 'done') {
                setCompileStatus(prev => prev ? { ...prev, phase: '', current_item: '' } : prev);
                loadStatus();
              } else if (eventType === 'worker_stopped') {
                setCompileStatus(prev => prev ? {
                  ...prev,
                  phase: '',
                  current_item: '',
                  worker_stopped: true,
                  worker_error: ev.Detail || 'compile worker stopped',
                } : prev);
                loadStatus();
              }
            } catch {
              // ignore malformed SSE payload
            }
            eventType = '';
          } else if (line.trim() === '') {
            eventType = '';
          }
        }
      }
    }).catch(() => {});

    return () => {
      active = false;
      clearInterval(timer);
      controller.abort();
    };
  }, []);

  useEffect(() => {
    if (search.length < 2) {
      setResults([]);
      return;
    }
    const timer = setTimeout(() => {
      fetchSearch(search).then(r => setResults(r.results || []));
    }, 300);
    return () => clearTimeout(timer);
  }, [search]);

  const toggle = (key: string) => {
    setExpanded(prev => ({ ...prev, [key]: !prev[key] }));
  };

  return (
    <aside class="w-full h-full border-r border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 flex flex-col overflow-hidden">
      {/* Header */}
      <div class="p-4 border-b border-gray-200 dark:border-gray-700 flex items-center justify-between">
        <h1 class="text-lg font-semibold text-gray-900 dark:text-white">
          <a href="/wiki/" onClick={(e) => { e.preventDefault(); onHome(); }} class="hover:text-blue-500 cursor-pointer">sage-wiki</a>
        </h1>
        <button
          onClick={onToggleTheme}
          title={theme === 'dark' ? 'Switch to light mode' : 'Switch to dark mode'}
          class="p-1.5 rounded-md hover:bg-gray-100 dark:hover:bg-gray-800 text-gray-500 dark:text-gray-400 transition-colors"
        >
          {theme === 'dark' ? (
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="5"/><path d="M12 1v2M12 21v2M4.22 4.22l1.42 1.42M18.36 18.36l1.42 1.42M1 12h2M21 12h2M4.22 19.78l1.42-1.42M18.36 5.64l1.42-1.42"/></svg>
          ) : (
            <svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>
          )}
        </button>
      </div>

      {/* Search */}
      <div class="p-3">
        <input
          ref={searchRef}
          type="text"
          placeholder="Search... ( / )"
          value={search}
          onInput={(e) => setSearch((e.target as HTMLInputElement).value)}
          onKeyDown={(e) => { if (e.key === 'Escape') { setSearch(''); (e.target as HTMLInputElement).blur(); } }}
          class="w-full px-3 py-2 text-sm border border-gray-300 dark:border-gray-600 rounded-md bg-gray-50 dark:bg-gray-800 text-gray-900 dark:text-white focus:ring-2 focus:ring-blue-500 focus:border-transparent"
        />
      </div>

      {/* Search results */}
      {results.length > 0 && (
        <div class="px-3 pb-2">
          <div class="text-xs text-gray-500 mb-1">{results.length} results</div>
          {results.map(r => (
            <button
              key={r.id}
              onClick={() => { onNavigate(r.path); setSearch(''); }}
              class="w-full text-left px-2 py-1.5 text-sm rounded hover:bg-gray-100 dark:hover:bg-gray-800 truncate"
            >
              <span class="text-blue-600 dark:text-blue-400">{r.path.split('/').pop()?.replace('.md', '')}</span>
              <span class="text-gray-400 text-xs ml-1">{r.score.toFixed(3)}</span>
            </button>
          ))}
        </div>
      )}

      {/* File tree */}
      <nav class="flex-1 overflow-y-auto px-3 py-2">
        {tree && ['concepts', 'summaries', 'outputs'].map(section => {
          const files = (tree as any)[section] as any[] || [];
          if (files.length === 0) return null;

          return (
            <div key={section} class="mb-3">
              <button
                onClick={() => toggle(section)}
                class="flex items-center w-full text-xs font-semibold uppercase text-gray-500 dark:text-gray-400 mb-1 hover:text-gray-700"
              >
                <span class="mr-1">{expanded[section] ? '▼' : '▶'}</span>
                {section} ({files.length})
              </button>
              {expanded[section] && files.map((f: any) => (
                <button
                  key={f.path}
                  title={f.name}
                  onClick={() => onNavigate(f.path)}
                  class={`w-full text-left px-2 py-1 text-sm rounded truncate ${
                    currentPath === f.path
                      ? 'bg-blue-100 dark:bg-blue-900 text-blue-700 dark:text-blue-300'
                      : 'hover:bg-gray-100 dark:hover:bg-gray-800 text-gray-700 dark:text-gray-300'
                  }`}
                >
                  {f.name}
                </button>
              ))}
            </div>
          );
        })}
      </nav>

      {/* Compile progress */}
      {(() => {
        if (!compileStatus) return null;
        const queueTotal = compileStatus.pending + compileStatus.leased + compileStatus.done + compileStatus.failed;
        if (queueTotal === 0 && !compileStatus.phase && !compileStatus.worker_stopped) return null;
        const pct = queueTotal > 0 ? Math.round((compileStatus.done * 100) / queueTotal) : 0;
        const parts: string[] = [];
        if (compileStatus.leased > 0) parts.push(`进行中 ${compileStatus.leased}`);
        if (compileStatus.pending > 0) parts.push(`待处理 ${compileStatus.pending}`);
        if (compileStatus.failed > 0) parts.push(`失败 ${compileStatus.failed}`);
        return (
          <div class="px-3 py-2.5 border-t border-gray-200 dark:border-gray-700 bg-gray-50 dark:bg-gray-800/60 text-xs">
            <div class="flex items-center justify-between text-gray-700 dark:text-gray-200 mb-1">
              <span>编译进度</span>
              <span class="font-mono">{compileStatus.done} / {queueTotal} ({pct}%)</span>
            </div>
            <div class="w-full h-1.5 bg-gray-200 dark:bg-gray-700 rounded overflow-hidden mb-1.5">
              <div class={`h-full transition-all duration-300 ${compileStatus.worker_stopped ? 'bg-red-500' : 'bg-blue-500'}`} style={{ width: `${pct}%` }} />
            </div>
            {parts.length > 0 && (
              <div class="text-gray-500 dark:text-gray-400 break-words">{parts.join(' · ')}</div>
            )}
            {compileStatus.phase && (
              <div class="mt-1 pt-1 border-t border-gray-200 dark:border-gray-700 text-gray-600 dark:text-gray-300">
                <div class="break-words">
                  {compileStatus.phase}
                  {(compileStatus.phase_total ?? 0) > 0 && ` (${compileStatus.phase_done ?? 0}/${compileStatus.phase_total})`}
                </div>
                {compileStatus.current_item && (
                  <div
                    class="mt-0.5 text-gray-500 dark:text-gray-400 break-all whitespace-normal leading-snug"
                    title={compileStatus.current_item}
                  >
                    {compileStatus.current_item}
                  </div>
                )}
              </div>
            )}
            {compileStatus.worker_stopped && (
              <div class="mt-1.5 p-2 rounded border border-red-300 dark:border-red-700 bg-red-50 dark:bg-red-950/60 text-red-700 dark:text-red-300">
                <div class="font-semibold">后台编译已停止</div>
                {compileStatus.worker_error && (
                  <div class="mt-0.5 break-all whitespace-normal leading-snug">
                    {compileStatus.worker_error}
                  </div>
                )}
              </div>
            )}
          </div>
        );
      })()}
    </aside>
  );
}
