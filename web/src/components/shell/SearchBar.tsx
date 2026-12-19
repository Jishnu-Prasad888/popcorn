import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { useLocation, useNavigate, useSearchParams } from 'react-router-dom';
import { Search } from 'lucide-react';

/** The search box in the top bar. */
export function SearchBar() {
  const navigate = useNavigate();
  const location = useLocation();
  const [params] = useSearchParams();
  const onSearch = location.pathname === '/search';
  const query = onSearch ? (params.get('q') ?? '') : '';
  const [value, setValue] = useState(query);
  // The query the box last agreed with. When the address changes by anything
  // but typing (a suggestion, Back, leaving search), the box follows it.
  const [agreed, setAgreed] = useState(query);
  if (query !== agreed) {
    setAgreed(query);
    setValue(query);
  }
  const inputRef = useRef<HTMLInputElement>(null);

  // "/" focuses search from anywhere outside a text field.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement;
      if (e.key === '/' && !/^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName) && !t.isContentEditable) {
        e.preventDefault();
        inputRef.current?.focus();
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  // Results follow the typing, from any page.
  useEffect(() => {
    if (value === agreed || (!onSearch && !value.trim())) return;
    const t = window.setTimeout(() => {
      setAgreed(value);
      navigate(`/search?q=${encodeURIComponent(value)}`, { replace: onSearch });
    }, 250);
    return () => window.clearTimeout(t);
  }, [value, agreed, onSearch, navigate]);

  // Opening search with nothing asked yet means wanting to type.
  useEffect(() => {
    if (onSearch && !query) inputRef.current?.focus();
    // Only on arriving, not each time the box is emptied.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [onSearch]);

  const submit = (e: FormEvent) => {
    e.preventDefault();
    setAgreed(value);
    navigate(`/search?q=${encodeURIComponent(value.trim())}`, { replace: onSearch });
  };

  return (
    <form className="shell-search" role="search" onSubmit={submit}>
      <Search size={17} aria-hidden="true" />
      <input
        ref={inputRef}
        type="search"
        value={value}
        onChange={(e) => setValue(e.target.value)}
        placeholder="Search titles, people, genres"
        aria-label="Search titles, people and genres"
      />
      <kbd aria-hidden="true">/</kbd>
    </form>
  );
}
