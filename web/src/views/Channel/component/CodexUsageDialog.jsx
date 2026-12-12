import PropTypes from 'prop-types';
import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Icon } from '@iconify/react';
import ConfirmDialog from 'ui-component/confirm-dialog';
import { showError, showSuccess } from 'utils/common';

import {
  Alert,
  Box,
  Button,
  Chip,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  Grid,
  LinearProgress,
  Paper,
  Stack,
  Typography,
  Accordion,
  AccordionDetails,
  AccordionSummary,
  CircularProgress
} from '@mui/material';

import {
  formatCodexFetchedAt,
  formatCodexPlanType,
  formatCodexResetAt,
  formatCodexResetCountdown,
  formatCodexWindowSummary,
  getCodexUsageWindow,
  resetCodexUsageCredit,
  resolveCodexUsageRatio
} from './codexUsage';

const limitReasonKeys = new Map([
  ['rate_limit_reached', 'channel_row.codexRateLimitReached'],
  ['workspace_owner_credits_depleted', 'channel_row.codexOwnerCreditsDepleted'],
  ['workspace_member_credits_depleted', 'channel_row.codexMemberCreditsDepleted'],
  ['workspace_owner_usage_limit_reached', 'channel_row.codexOwnerUsageLimitReached'],
  ['workspace_member_usage_limit_reached', 'channel_row.codexMemberUsageLimitReached']
]);

function usageStatusMeta(t, snapshot) {
  if (snapshot?.allowed === true && snapshot?.limit_reached !== true) {
    return { label: t('channel_row.codexAvailable'), color: 'success' };
  }
  if (snapshot?.limit_reached === true || snapshot?.allowed === false) {
    return { label: t('channel_row.codexLimited'), color: 'error' };
  }
  return { label: t('channel_row.codexPending'), color: 'default' };
}

function usageToneColor(theme, ratio) {
  if (ratio == null) {
    return theme.palette.text.disabled;
  }
  if (ratio >= 0.9) {
    return theme.palette.error.main;
  }
  if (ratio >= 0.7) {
    return theme.palette.warning.main;
  }
  return theme.palette.success.main;
}

function UsageWindowCard({ t, title, windowData, nowSeconds }) {
  const ratio = resolveCodexUsageRatio(windowData);
  const progressValue = ratio == null ? 0 : Math.min(100, Math.max(0, ratio * 100));
  const ratioLabel = ratio == null ? '--' : `${Math.round(ratio * 100)}%`;

  return (
    <Paper
      variant="outlined"
      sx={{
        p: 2,
        height: '100%'
      }}
    >
      <Stack spacing={1.5}>
        <Typography variant="subtitle2" color="text.secondary">
          {title}
        </Typography>
        <Typography variant="h4">{formatCodexWindowSummary(windowData)}</Typography>
        <LinearProgress
          aria-label={title}
          aria-valuetext={ratioLabel}
          variant="determinate"
          value={progressValue}
          sx={{
            height: 8,
            borderRadius: 999,
            '& .MuiLinearProgress-bar': {
              backgroundColor: (theme) => usageToneColor(theme, ratio)
            }
          }}
        />
        <Stack spacing={0.5}>
          <Typography variant="caption" color="text.secondary">
            {ratioLabel}
          </Typography>
          <Typography variant="caption" color="text.secondary">
            {windowData ? `${windowData.window_seconds || '--'}s` : '--'}
          </Typography>
          <Typography variant="caption" color="text.secondary">
            {`${t('channel_row.codexResetTime')}: ${formatCodexResetAt(windowData)}`}
          </Typography>
          <Typography variant="caption" color="text.secondary">
            {`${t('channel_row.codexResetIn')}: ${formatCodexResetCountdown(windowData, t, nowSeconds)}`}
          </Typography>
        </Stack>
      </Stack>
    </Paper>
  );
}

function usageWindowTitle(t, windowData) {
  if (windowData.window_key === 'five_hour') return t('channel_row.codex5hWindow');
  if (windowData.window_key === 'weekly') return t('channel_row.codexWeeklyWindow');
  return t(windowData.label === 'Secondary' ? 'channel_row.codexSecondaryWindow' : 'channel_row.codexPrimaryWindow');
}

function AdditionalRateLimit({ t, limit, nowSeconds }) {
  const status = usageStatusMeta(t, limit);
  const { limit_name: name, metered_feature: feature, windows } = limit;
  return (
    <Stack spacing={1} sx={{ overflowWrap: 'anywhere' }}>
      <Stack direction="row" spacing={1} alignItems="center" flexWrap="wrap" useFlexGap>
        <Typography component="h4" variant="subtitle1">
          {name || feature}
        </Typography>
        <Chip label={status.label} size="small" color={status.color} />
        {feature && name && feature !== name ? (
          <Typography variant="body2" color="text.secondary">
            {t('channel_row.codexMeteredFeature')}: {feature}
          </Typography>
        ) : null}
      </Stack>
      {windows?.length > 0 ? (
        <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { md: 'repeat(2, minmax(0, 1fr))' } }}>
          {windows.map((windowData) => (
            <UsageWindowCard
              key={windowData.label}
              t={t}
              title={usageWindowTitle(t, windowData)}
              windowData={windowData}
              nowSeconds={nowSeconds}
            />
          ))}
        </Box>
      ) : null}
    </Stack>
  );
}

export default function CodexUsageDialog({ open, record, snapshot, loading, errorText, onRefresh, onClose }) {
  const { t } = useTranslation();
  const [nowSeconds, setNowSeconds] = useState(() => Math.floor(Date.now() / 1000));
  const [resetConfirmOpen, setResetConfirmOpen] = useState(false);
  const [resetting, setResetting] = useState(false);
  const statusMeta = usageStatusMeta(t, snapshot);
  const reason = snapshot?.rate_limit_reached_type;
  const reasonKey = limitReasonKeys.get(reason);
  const fiveHourWindow = getCodexUsageWindow(snapshot, 'five_hour');
  const weeklyWindow = getCodexUsageWindow(snapshot, 'weekly');
  const rawPayload = snapshot?.raw == null ? '' : typeof snapshot.raw === 'string' ? snapshot.raw : JSON.stringify(snapshot.raw, null, 2);
  const resetCreditCount = Number(snapshot?.rate_limit_reset_credits?.available_count);
  const hasResetCreditCount = Number.isFinite(resetCreditCount);
  const canResetCredit = hasResetCreditCount && resetCreditCount > 0;

  const handleResetCredit = async () => {
    if (!record?.id || resetting) {
      return;
    }

    setResetting(true);
    try {
      await resetCodexUsageCredit(record.id);
      showSuccess(t('channel_row.codexResetCreditSuccess'));
      setResetConfirmOpen(false);
      if (typeof onRefresh === 'function') {
        await onRefresh();
      }
    } catch (error) {
      showError(error?.message || t('channel_row.codexResetCreditFailed'));
    } finally {
      setResetting(false);
    }
  };

  useEffect(() => {
    if (!open) {
      setResetConfirmOpen(false);
      return undefined;
    }

    setNowSeconds(Math.floor(Date.now() / 1000));
    const timer = window.setInterval(() => {
      setNowSeconds(Math.floor(Date.now() / 1000));
    }, 1000);

    return () => {
      window.clearInterval(timer);
    };
  }, [open]);

  return (
    <Dialog open={open} onClose={onClose} fullWidth maxWidth="md">
      <DialogTitle>{t('channel_row.codexUsageDetail')}</DialogTitle>
      <DialogContent dividers>
        {loading && !snapshot ? (
          <Box sx={{ display: 'flex', justifyContent: 'center', py: 6 }}>
            <CircularProgress size={28} />
          </Box>
        ) : (
          <Stack spacing={2}>
            {errorText && <Alert severity="warning">{errorText || t('channel_row.codexUsageUnavailable')}</Alert>}

            <Paper variant="outlined" sx={{ p: 2 }}>
              <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1.5} justifyContent="space-between" alignItems={{ sm: 'center' }}>
                <Stack direction="row" spacing={1} alignItems="center" flexWrap="wrap">
                  <Typography variant="subtitle1" sx={{ fontWeight: 700 }}>
                    {record?.name || '--'}
                  </Typography>
                  <Chip label={formatCodexPlanType(snapshot?.plan_type)} size="small" color="primary" variant="outlined" />
                  <Chip label={statusMeta.label} size="small" color={statusMeta.color} />
                  <Chip
                    label={`${t('channel_row.codexUpstreamStatus')}: ${snapshot?.upstream_status ?? '--'}`}
                    size="small"
                    variant="outlined"
                  />
                  <Chip
                    label={`${t('channel_row.codexResetCreditsRemaining')}: ${hasResetCreditCount ? resetCreditCount : '--'}`}
                    size="small"
                    color={canResetCredit ? 'info' : 'default'}
                    variant="outlined"
                  />
                </Stack>
                <Stack direction="row" spacing={1} flexWrap="wrap" useFlexGap>
                  <Button
                    size="small"
                    color="warning"
                    variant="outlined"
                    onClick={() => setResetConfirmOpen(true)}
                    disabled={loading || resetting || !canResetCredit}
                    startIcon={<Icon icon="solar:restart-bold-duotone" />}
                  >
                    {resetting ? t('channel_row.codexResettingCredit') : t('channel_row.codexResetCredit')}
                  </Button>
                  <Button
                    size="small"
                    onClick={onRefresh}
                    disabled={loading || resetting}
                    startIcon={<Icon icon="solar:refresh-bold-duotone" />}
                  >
                    {t('channel_row.codexRefresh')}
                  </Button>
                </Stack>
              </Stack>

              {reason ? (
                <Typography variant="body2" sx={{ mt: 1, overflowWrap: 'anywhere' }}>
                  {t('channel_row.codexLimitReason')}: {reasonKey ? t(reasonKey) : reason}
                </Typography>
              ) : null}

              <Divider sx={{ my: 2 }} />

              <Grid container spacing={2}>
                <Grid item xs={12} sm={4}>
                  <Typography variant="caption" color="text.secondary">
                    {t('channel_row.codexUserId')}
                  </Typography>
                  <Typography variant="body2" sx={{ wordBreak: 'break-all' }}>
                    {snapshot?.account?.user_id || '--'}
                  </Typography>
                </Grid>
                <Grid item xs={12} sm={4}>
                  <Typography variant="caption" color="text.secondary">
                    {t('channel_row.codexEmail')}
                  </Typography>
                  <Typography variant="body2" sx={{ wordBreak: 'break-all' }}>
                    {snapshot?.account?.email || '--'}
                  </Typography>
                </Grid>
                <Grid item xs={12} sm={4}>
                  <Typography variant="caption" color="text.secondary">
                    {t('channel_row.codexAccountId')}
                  </Typography>
                  <Typography variant="body2" sx={{ wordBreak: 'break-all' }}>
                    {snapshot?.account?.account_id || '--'}
                  </Typography>
                </Grid>
                <Grid item xs={12}>
                  <Typography variant="caption" color="text.secondary">
                    {t('channel_row.codexFetchedAt')}
                  </Typography>
                  <Typography variant="body2">{formatCodexFetchedAt(snapshot)}</Typography>
                </Grid>
              </Grid>
            </Paper>

            <Grid container spacing={2}>
              <Grid item xs={12} md={6}>
                <UsageWindowCard t={t} title={t('channel_row.codex5hWindow')} windowData={fiveHourWindow} nowSeconds={nowSeconds} />
              </Grid>
              <Grid item xs={12} md={6}>
                <UsageWindowCard t={t} title={t('channel_row.codexWeeklyWindow')} windowData={weeklyWindow} nowSeconds={nowSeconds} />
              </Grid>
            </Grid>

            {snapshot?.additional_rate_limits?.length > 0 ? (
              <Stack component="section" spacing={2}>
                <Typography component="h3" variant="h5">
                  {t('channel_row.codexAdditionalRateLimits')}
                </Typography>
                {snapshot.additional_rate_limits.map((limit, index) => (
                  <AdditionalRateLimit key={`${limit.metered_feature}-${index}`} t={t} limit={limit} nowSeconds={nowSeconds} />
                ))}
              </Stack>
            ) : null}

            <Accordion disableGutters>
              <AccordionSummary expandIcon={<Icon icon="solar:alt-arrow-down-bold" />}>
                <Typography variant="subtitle2">{t('channel_row.codexRawPayload')}</Typography>
              </AccordionSummary>
              <AccordionDetails>
                <Box
                  component="pre"
                  sx={{
                    m: 0,
                    p: 2,
                    borderRadius: 1,
                    bgcolor: 'grey.100',
                    overflow: 'auto',
                    fontSize: '0.75rem',
                    maxHeight: 360
                  }}
                >
                  {rawPayload || '--'}
                </Box>
              </AccordionDetails>
            </Accordion>
          </Stack>
        )}
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose}>{t('common.close')}</Button>
      </DialogActions>
      <ConfirmDialog
        open={resetConfirmOpen}
        onClose={() => {
          if (!resetting) {
            setResetConfirmOpen(false);
          }
        }}
        title={t('channel_row.codexResetCreditConfirmTitle')}
        content={t('channel_row.codexResetCreditConfirmContent', { count: hasResetCreditCount ? resetCreditCount : '--' })}
        action={
          <Button
            color="warning"
            variant="contained"
            onClick={handleResetCredit}
            disabled={resetting}
            startIcon={resetting ? <CircularProgress size={16} color="inherit" /> : <Icon icon="solar:restart-bold-duotone" />}
          >
            {resetting ? t('channel_row.codexResettingCredit') : t('channel_row.codexResetCredit')}
          </Button>
        }
      />
    </Dialog>
  );
}

CodexUsageDialog.propTypes = {
  open: PropTypes.bool,
  record: PropTypes.object,
  snapshot: PropTypes.object,
  loading: PropTypes.bool,
  errorText: PropTypes.string,
  onRefresh: PropTypes.func,
  onClose: PropTypes.func
};

AdditionalRateLimit.propTypes = {
  t: PropTypes.func,
  limit: PropTypes.object,
  nowSeconds: PropTypes.number
};

UsageWindowCard.propTypes = {
  t: PropTypes.func,
  title: PropTypes.string,
  windowData: PropTypes.object,
  nowSeconds: PropTypes.number
};
