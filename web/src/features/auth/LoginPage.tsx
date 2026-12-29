import { BrandLogo } from '@/shared/brand/BrandLogo';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { ArrowLeft, CircleAlert, Loader2, MailCheck } from 'lucide-react';
import { type FormEvent, type ReactNode, useEffect, useMemo, useRef, useState } from 'react';
import { Alert, AlertDescription } from '@/shared/ui/alert';
import { Button, ButtonLink } from '@/shared/ui/button';
import { Card, CardAction, CardContent, CardFooter, CardHeader } from '@/shared/ui/card';
import { Field, FieldDescription, FieldLabel } from '@/shared/ui/field';
import { Input } from '@/shared/ui/input';
import { InputOTP, InputOTPGroup, InputOTPSlot } from '@/shared/ui/input-otp';
import { REGEXP_ONLY_DIGITS } from 'input-otp';
import { sendMagicLink, verifyMagicLink } from '../../shared/auth/api';
import { useAuth } from '../../shared/auth/context';
import { returnToFromSearch } from '../../shared/auth/redirects';
import { useI18n } from '../../shared/i18n';
import { handleSpaLinkClick } from '../../shared/navigation/spa-navigation';
import { documentationHref } from '../../shared/documentation';

type LoginStep = 'email' | 'code';

type LoginFlowProps = {
  initialEmail?: string;
  onSendMagicLink?: (emailAddress: string) => Promise<unknown>;
  onVerifyMagicLink?: (emailAddress: string, code: string) => Promise<unknown>;
  onAuthenticated: () => Promise<void> | void;
};

const otpSlotIndexes = [0, 1, 2, 3, 4, 5] as const;

const topNavItems = [
  { id: 'auth.login.topNav.developerDocs', label: 'Developer Docs', path: 'overview' },
  { id: 'auth.login.topNav.apiReference', label: 'API Reference', path: 'api/overview' },
  { id: 'auth.login.topNav.quickstarts', label: 'Quickstarts', path: 'quickstart' },
] as const;

export function LoginPage() {
  const { status, refresh } = useAuth();
  const location = useLocation();
  const navigate = useNavigate();
  const returnTo = useMemo(
    () => returnToFromSearch(location.searchStr || window.location.search),
    [location.searchStr],
  );
  const { msg } = useI18n();

  useEffect(() => {
    if (status === 'authenticated') {
      void navigate({ href: returnTo, replace: true });
    }
  }, [navigate, returnTo, status]);

  if (status === 'loading' || status === 'authenticated') {
    return (
      <LoginShell>
        <section className="flex w-full items-center justify-center">
          <Card className="w-full max-w-md">
            <CardContent className="py-8 text-sm text-muted-foreground">
              {msg('app.loading', 'Loading Open Managed Agents...')}
            </CardContent>
          </Card>
        </section>
      </LoginShell>
    );
  }

  return (
    <LoginFlow
      onAuthenticated={async () => {
        await refresh();
      }}
    />
  );
}

export function LoginFlow({
  initialEmail = '',
  onSendMagicLink = sendMagicLink,
  onVerifyMagicLink = verifyMagicLink,
  onAuthenticated,
}: LoginFlowProps) {
  const { msg } = useI18n();
  const [step, setStep] = useState<LoginStep>('email');
  const [email, setEmail] = useState(initialEmail);
  const [submittedEmail, setSubmittedEmail] = useState(initialEmail);
  const [code, setCode] = useState('');
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [isResending, setIsResending] = useState(false);
  const isSubmittingRef = useRef(false);

  function loginErrorMessage(err: unknown, fallback: string) {
    const apiError = err as { code?: unknown } | undefined;
    return apiError?.code === 'email_domain_not_allowed'
      ? msg('auth.login.emailDomainNotAllowed', 'Use an approved email address to sign in.')
      : errorMessage(err, fallback);
  }

  async function handleEmailSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const normalizedEmail = email.trim();
    setError(null);
    setNotice(null);

    if (!isValidEmail(normalizedEmail)) {
      setError(msg('auth.login.invalidEmail', 'Enter a valid email address.'));
      return;
    }

    setIsSubmitting(true);
    try {
      await onSendMagicLink(normalizedEmail);
      setSubmittedEmail(normalizedEmail);
      setStep('code');
    } catch (err) {
      setError(loginErrorMessage(err, msg('auth.login.sendCodeFailed', 'Could not send a code. Try again.')));
    } finally {
      setIsSubmitting(false);
    }
  }

  async function submitVerificationCode(codeValue: string) {
    if (isSubmittingRef.current) {
      return;
    }
    setError(null);
    setNotice(null);

    if (codeValue.length !== 6) {
      setError(msg('auth.login.codeLengthError', 'Enter the 6-digit verification code.'));
      return;
    }

    isSubmittingRef.current = true;
    setIsSubmitting(true);
    try {
      await onVerifyMagicLink(submittedEmail, codeValue);
      await onAuthenticated();
    } catch (err) {
      const apiError = err as { status?: unknown; code?: unknown } | undefined;
      setError(
        apiError?.status === 401 && apiError.code === 'authentication_error'
          ? msg('auth.login.invalidOrExpiredCode', 'Verification code is invalid or expired')
          : loginErrorMessage(err, msg('auth.login.verifyCodeFailed', 'Could not verify that code. Try again.')),
      );
    } finally {
      isSubmittingRef.current = false;
      setIsSubmitting(false);
    }
  }

  async function handleCodeSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    await submitVerificationCode(code);
  }

  function handleCodeChange(rawValue: string) {
    const nextCode = rawValue.replace(/\D/g, '').slice(0, 6);
    setCode(nextCode);
    if (nextCode.length === 6 && nextCode !== code) {
      void submitVerificationCode(nextCode);
    }
  }

  async function handleResend() {
    setError(null);
    setNotice(null);
    setIsResending(true);
    try {
      await onSendMagicLink(submittedEmail);
      setNotice(msg('auth.login.codeResent', 'A new code was sent.'));
    } catch (err) {
      setError(loginErrorMessage(err, msg('auth.login.resendFailed', 'Could not resend the code. Try again.')));
    } finally {
      setIsResending(false);
    }
  }

  return (
    <LoginShell>
      <section className="flex w-full items-center justify-center">
        {step === 'email' ? (
          <form className="w-full max-w-[420px]" onSubmit={handleEmailSubmit}>
            <Card className="w-full">
              <CardHeader className="space-y-2">
                <h1 className="text-2xl font-medium leading-8">{msg('auth.login.signIn', 'Sign in')}</h1>
              </CardHeader>
              <CardContent className="space-y-5">
                <Field className="gap-2">
                  <FieldLabel htmlFor="login-email">
                    {msg('auth.login.email', 'Email')} <span aria-hidden="true">*</span>
                  </FieldLabel>
                  <Input
                    id="login-email"
                    autoComplete="email"
                    className="h-11"
                    inputMode="email"
                    onChange={(event) => setEmail(event.target.value)}
                    placeholder={msg('auth.login.emailPlaceholder', 'name@company.com')}
                    type="email"
                    value={email}
                  />
                  <FieldDescription>
                    {msg('auth.login.emailHelp', "We'll send a one-time 6-digit verification code.")}
                  </FieldDescription>
                </Field>

                <StatusMessage error={error} notice={notice} />
              </CardContent>
              <CardFooter className="flex-col gap-3 border-0 bg-transparent pt-0">
                <Button className="h-10 w-full" disabled={isSubmitting} type="submit">
                  {isSubmitting ? <Loader2 className="mr-2 size-4 animate-spin" aria-hidden="true" /> : null}
                  {msg('auth.login.continueWithEmail', 'Continue with email')}
                </Button>
              </CardFooter>
            </Card>
          </form>
        ) : (
          <form className="w-full max-w-[420px]" onSubmit={handleCodeSubmit}>
            <Card className="w-full">
              <CardHeader className="space-y-2">
                <CardAction>
                  <Button
                    onClick={() => {
                      setStep('email');
                      setCode('');
                      setError(null);
                      setNotice(null);
                    }}
                    size="sm"
                    type="button"
                    variant="ghost"
                  >
                    <ArrowLeft className="size-4" aria-hidden="true" />
                    {msg('auth.login.changeEmail', 'Change email')}
                  </Button>
                </CardAction>
                <h1 className="text-2xl font-medium leading-8">{msg('auth.login.verifyEmail', 'Verify email')}</h1>
              </CardHeader>
              <CardContent className="space-y-5">
                <Field className="gap-2">
                  <FieldLabel htmlFor="login-code">
                    {msg('auth.login.verificationCode', 'Verification code')}
                  </FieldLabel>
                  <FieldDescription className="break-words">
                    {msg(
                      'auth.login.codeSentTo',
                      'We sent a 6-digit code for {email}. Check your email or Feishu messages.',
                      {
                        email: submittedEmail,
                      },
                    )}
                  </FieldDescription>
                  <InputOTP
                    id="login-code"
                    aria-disabled={isSubmitting || undefined}
                    autoComplete="one-time-code"
                    autoFocus
                    containerClassName="w-full"
                    inputMode="numeric"
                    maxLength={6}
                    onChange={(nextValue) => {
                      if (!isSubmitting) {
                        handleCodeChange(nextValue);
                      }
                    }}
                    pasteTransformer={(pasted) => pasted.replace(/\D/g, '')}
                    pattern={REGEXP_ONLY_DIGITS}
                    pushPasswordManagerStrategy="none"
                    readOnly={isSubmitting}
                    value={code}
                  >
                    <InputOTPGroup className="grid w-full grid-cols-6 gap-2 sm:gap-2.5">
                      {otpSlotIndexes.map((index) => (
                        <InputOTPSlot
                          key={index}
                          index={index}
                          className="h-12 w-full rounded-lg border-[0.5px] border-input bg-background font-mono text-base font-medium shadow-none first:rounded-lg first:border-[0.5px] last:rounded-lg data-[active=true]:border-foreground data-[active=true]:ring-[0.5px] data-[active=true]:ring-foreground"
                        />
                      ))}
                    </InputOTPGroup>
                  </InputOTP>
                </Field>

                <StatusMessage error={error} notice={notice} />
              </CardContent>
              <CardFooter className="flex-col gap-2 border-0 bg-transparent pt-0">
                <Button className="h-10 w-full" disabled={isSubmitting} type="submit">
                  {isSubmitting ? <Loader2 className="mr-2 size-4 animate-spin" aria-hidden="true" /> : null}
                  {msg('auth.login.verifyEmail', 'Verify email')}
                </Button>
                <Button
                  className="w-full"
                  disabled={isResending}
                  onClick={handleResend}
                  size="lg"
                  type="button"
                  variant="ghost"
                >
                  {isResending ? msg('auth.login.sending', 'Sending...') : msg('auth.login.resendCode', 'Resend code')}
                </Button>
              </CardFooter>
            </Card>
          </form>
        )}
      </section>
    </LoginShell>
  );
}

function LoginShell({ children }: { children: ReactNode }) {
  const { locale, msg } = useI18n();

  return (
    <div className="flex min-h-dvh flex-col bg-background text-foreground">
      <header className="shrink-0 border-b-[0.5px] border-border bg-background">
        <div className="mx-auto flex h-16 max-w-7xl items-center justify-between px-5 lg:px-8">
          <a
            className="inline-flex items-center gap-2 text-sm font-semibold tracking-tight text-foreground"
            href="/"
            onClick={(event) => handleSpaLinkClick(event, '/')}
          >
            <BrandLogo decorative />
            <span className="ml-2 border-l-[0.5px] border-border pl-4 text-xs text-muted-foreground sm:text-sm">
              {msg('app.productName', 'Open Managed Agents')}
            </span>
          </a>
          <nav className="hidden items-center gap-1 md:flex">
            {topNavItems.map((item) => (
              <ButtonLink
                key={item.id}
                href={documentationHref(item.path, locale)}
                rel="noreferrer"
                size="sm"
                target="_blank"
                variant="ghost"
              >
                {msg(item.id, item.label)}
              </ButtonLink>
            ))}
          </nav>
        </div>
      </header>

      <main className="mx-auto flex w-full max-w-7xl flex-1 items-center justify-center px-5 py-6 lg:px-8">
        {children}
      </main>
    </div>
  );
}

function StatusMessage({ error, notice }: { error: string | null; notice: string | null }) {
  if (!error && !notice) {
    return null;
  }

  return (
    <Alert role={error ? 'alert' : 'status'} variant={error ? 'destructive' : 'default'}>
      {error ? <CircleAlert aria-hidden="true" /> : <MailCheck aria-hidden="true" />}
      <AlertDescription>{error ?? notice}</AlertDescription>
    </Alert>
  );
}

function isValidEmail(value: string) {
  return /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(value);
}

function errorMessage(error: unknown, fallback: string) {
  if (error && typeof error === 'object' && 'message' in error) {
    const message = (error as { message?: unknown }).message;
    if (typeof message === 'string' && message.trim() !== '') {
      return message;
    }
  }
  return fallback;
}
