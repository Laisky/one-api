import { Button } from '@/components/ui/button';
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card';
import { isSafeInternalPath } from '@/lib/api';
import { nativeProofContinuePath, setNativeProofNavigation, startCentralNativeProof } from '@/lib/native-proof-route';
import { useAuthStore } from '@/lib/stores/auth';
import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { LoginPage } from './LoginPage';

/** Default dashboard entry honors the server's exact noncached surface selector. */
export function DashboardLoginPage() {
  const { t } = useTranslation();
  const [mode, setMode] = useState<'loading' | 'independent' | 'unavailable'>('loading');
  const [params] = useSearchParams();
  const returnTo = params.get('redirect_to');
  useEffect(() => {
    let active = true;
    void fetch('/api/auth/login-surface', { credentials: 'same-origin', cache: 'no-store' })
      .then(async (response) => {
        if (!response.ok) throw new Error('login surface unavailable');
        const value = await response.json();
        if (!active) return;
        if (value.mode === 'sso') startCentralNativeProof(returnTo);
        else if (value.mode === 'independent') { setNativeProofNavigation(false); setMode('independent'); }
        else setMode('unavailable');
      }).catch(() => { if (active) setMode('unavailable'); });
    return () => { active = false; };
  }, [returnTo]);
  if (mode === 'independent') return <LoginPage />;
  return <Card><CardHeader><CardTitle>{t('auth.login.title')}</CardTitle></CardHeader><CardContent>
    {mode === 'loading' ? <div role="status" className="h-5 w-5 animate-spin rounded-full border-2 border-t-transparent" /> :
      <><p>{t('auth.login.failed')}</p><Button asChild><a href="/auth/native/login">{t('auth.login.back_to_login')}</a></Button></>}
  </CardContent></Card>;
}

/** Independent native recovery retains the original credential and MFA UI. */
export function NativeRecoveryPage() {
  const [params] = useSearchParams();
  useEffect(() => { setNativeProofNavigation(params.get('redirect_to') === nativeProofContinuePath); }, [params]);
  return <LoginPage />;
}

/** Returning from a verified central grant rehydrates only the already established native cookie session. */
export function NativeSSOCompletionPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const login = useAuthStore((state) => state.login);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let active = true;
    setNativeProofNavigation(false);
    void fetch('/api/user/self',{credentials:'same-origin',cache:'no-store'}).then(async (response) => {
      if (!response.ok) throw new Error('native session unavailable');
      const data = await response.json();
      if (!active) return;
      if (data?.success !== true || typeof data?.data?.uuid !== 'string') { setFailed(true); return; }
      login(data.data, '');
      let target = '/dashboard';
      try { const response = await fetch('/api/auth/native-return',{method:'POST',credentials:'same-origin',cache:'no-store'}); const result = response.ok ? await response.json() : null; const path = result?.path; if (typeof path === 'string' && isSafeInternalPath(path) && !/^\/(login|auth|api|oauth)(\/|$)/.test(path)) target = path; } catch { /* Existing valid native session can still reach its dashboard. */ }
      if (active) navigate(target, { replace: true });
    }).catch(() => { if (active) setFailed(true); });
    return () => { active = false; };
  }, [login, navigate]);
  return <Card><CardHeader><CardTitle>{t('auth.login.title')}</CardTitle></CardHeader><CardContent>
    {failed ? <><p>{t('auth.login.failed')}</p><Button asChild><a href="/auth/native/login">{t('auth.login.back_to_login')}</a></Button></> : <div role="status" className="h-5 w-5 animate-spin rounded-full border-2 border-t-transparent" />}
  </CardContent></Card>;
}
