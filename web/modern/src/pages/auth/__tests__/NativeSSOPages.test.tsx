import { render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { isSafeInternalPath } from '@/lib/api';
import { setNativeProofNavigation, startCentralNativeProof } from '@/lib/native-proof-route';
import { useAuthStore } from '@/lib/stores/auth';
import { DashboardLoginPage, NativeRecoveryPage, NativeSSOCompletionPage } from '../NativeSSOPages';

vi.mock('../LoginPage', () => ({ LoginPage: () => <div>Native credential UI</div> }));
vi.mock('@/lib/api');
vi.mock('@/lib/native-proof-route', () => ({ nativeProofContinuePath: '/auth/native/proof/continue', setNativeProofNavigation: vi.fn(), startCentralNativeProof: vi.fn() }));
vi.mock('@/lib/stores/auth');
const login = vi.fn();
const mockFetch = vi.fn();

describe('native SSO browser front door', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.stubGlobal('fetch', mockFetch);
    vi.mocked(useAuthStore).mockImplementation((selector: any) => selector({login}));
  });
  afterEach(() => vi.unstubAllGlobals());

  it('uses the independent original native login when the server selects independent', async () => {
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>({mode:'independent'})});
    render(<MemoryRouter><DashboardLoginPage /></MemoryRouter>);
    expect(await screen.findByText('Native credential UI')).toBeVisible();
    expect(startCentralNativeProof).not.toHaveBeenCalled();
  });
  it('delegates to the fixed central entry without a redundant login selection', async () => {
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>({mode:'sso'})});
    render(<MemoryRouter><DashboardLoginPage /></MemoryRouter>);
    await waitFor(()=>expect(startCentralNativeProof).toHaveBeenCalledTimes(1));
    expect(screen.queryByText('Native credential UI')).not.toBeInTheDocument();
  });
  it('does not silently downgrade when the configuration service fails', async () => {
    mockFetch.mockRejectedValueOnce(new Error('unavailable'));
    render(<MemoryRouter><DashboardLoginPage /></MemoryRouter>);
    const link=await screen.findByRole('link');
    expect(link).toHaveAttribute('href','/auth/native/login');
    expect(screen.queryByText('Native credential UI')).not.toBeInTheDocument();
  });
  it('keeps the independent native entry and explicitly marks only the fixed continuation', async () => {
    render(<MemoryRouter initialEntries={['/auth/native/login?redirect_to=%2Fauth%2Fnative%2Fproof%2Fcontinue']}><NativeRecoveryPage /></MemoryRouter>);
    expect(await screen.findByText('Native credential UI')).toBeVisible();
    expect(setNativeProofNavigation).toHaveBeenCalledWith(true);
  });
  it('rehydrates the existing native cookie session without receiving a central bearer', async () => {
    const user={uuid:'018f0000-0000-7000-8000-000000000971',username:'fixture'};
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>({success:true,data:user})}).mockResolvedValueOnce({ok:false});
    render(<MemoryRouter initialEntries={['/auth/native/complete']}><Routes><Route path="/auth/native/complete" element={<NativeSSOCompletionPage />}/><Route path="/dashboard" element={<div>Dashboard</div>}/></Routes></MemoryRouter>);
    expect(await screen.findByText('Dashboard')).toBeVisible();
    expect(mockFetch).toHaveBeenCalledWith('/api/user/self',{credentials:'same-origin',cache:'no-store'});
    expect(login).toHaveBeenCalledWith(user,'');
  });
  it('restores only the server-provided safe local dashboard return', async () => {
    const user={uuid:'018f0000-0000-7000-8000-000000000971',username:'fixture'};
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>({success:true,data:user})}).mockResolvedValueOnce({ok:true,json:async()=>({path:'/settings'})});
    vi.mocked(isSafeInternalPath).mockReturnValueOnce(true);
    render(<MemoryRouter initialEntries={['/auth/native/complete']}><Routes><Route path="/auth/native/complete" element={<NativeSSOCompletionPage />}/><Route path="/settings" element={<div>Settings</div>}/></Routes></MemoryRouter>);
    expect(await screen.findByText('Settings')).toBeVisible();
    expect(login).toHaveBeenCalledWith(user,'');
  });
  it('fails closed if native dashboard authentication is absent', async () => {
    mockFetch.mockResolvedValueOnce({ok:true,json:async()=>({success:false})});
    render(<MemoryRouter><NativeSSOCompletionPage /></MemoryRouter>);
    expect(await screen.findByRole('link')).toHaveAttribute('href','/auth/native/login');
    expect(login).not.toHaveBeenCalled();
  });
});
