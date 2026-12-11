import { useTranslation } from 'next-export-i18n';
import { Card, Col, Row, Typography } from 'antd';
import Link from 'next/link';
import { FC, useContext, useEffect, useState } from 'react';
import dynamic from 'next/dynamic';
import { LogTable } from './LogTable';
import { OwncastLogo } from '../common/OwncastLogo/OwncastLogo';
import { NewsFeed } from './NewsFeed';
import { ConfigDetails } from '../../types/config-section';
import { ServerStatusContext } from '../../utils/server-status-context';
import AdminSettingsService from '../../services/admin-settings-service';

const { Paragraph, Text } = Typography;

const { Title } = Typography;
const { Meta } = Card;

// Lazy loaded components

const BookTwoTone = dynamic(() => import('@ant-design/icons/BookTwoTone'), {
  ssr: false,
});

const MessageTwoTone = dynamic(() => import('@ant-design/icons/MessageTwoTone'), {
  ssr: false,
});

const PlaySquareTwoTone = dynamic(() => import('@ant-design/icons/PlaySquareTwoTone'), {
  ssr: false,
});

const ProfileTwoTone = dynamic(() => import('@ant-design/icons/ProfileTwoTone'), {
  ssr: false,
});

const SRT_KEY_PLACEHOLDER = 'STREAM_KEY';

// srtStreamIdExample returns a streamid the server accepts, preferring the
// simplest enabled format. An empty list means every format is enabled
// (models.SRTStreamIDFormatsContains).
export function srtStreamIdExample(formats: string[]): string {
  const enabled = (format: string) => formats.length === 0 || formats.includes(format);
  if (enabled('raw-key')) return SRT_KEY_PLACEHOLDER;
  if (enabled('publish:/live/<key>')) return `publish:/live/${SRT_KEY_PLACEHOLDER}`;
  return `#!::r=live/${SRT_KEY_PLACEHOLDER},m=publish`;
}

function generateStreamURL(
  protocol: 'rtmp' | 'srt' | 'rtmps',
  serverURL: string,
  port: string | number,
  srtStreamIdFormats: string[] = [],
) {
  const host = serverURL.replace(/(^\w+:|^)\/\//, '');
  const formattedHost = host.includes(':') && !host.startsWith('[') ? `[${host}]` : host;
  if (protocol === 'srt') {
    // SRT has no path: the server reads the stream key from the streamid, in
    // one of the formats enabled in the SRT settings.
    return `srt://${formattedHost}:${port}?mode=caller&streamid=${srtStreamIdExample(srtStreamIdFormats)}`;
  }
  return `${protocol}://${formattedHost}:${port}/live`;
}

export type OfflineProps = {
  logs: any[];
  config: ConfigDetails;
};

export const Offline: FC<OfflineProps> = ({ logs = [], config }) => {
  const serverStatusData = useContext(ServerStatusContext);

  const { t } = useTranslation();
  const { serverConfig } = serverStatusData || {};
  const { rtmpServerPort, rtmpsServerPort, streamKeyOverridden } = serverConfig || {};
  const instanceUrl = global.window?.location.hostname || '';
  const [srtConfig, setSrtConfig] = useState<{
    enabled: boolean;
    port: number;
    streamIdFormats: string[];
  } | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    AdminSettingsService.getSRTConfig({ signal: controller.signal })
      .then(result => {
        if (!controller.signal.aborted && result?.config) {
          setSrtConfig({
            enabled: Boolean(result.config.enabled),
            port: Number(result.config.port) || 0,
            streamIdFormats: Array.isArray(result.config.streamIdFormats)
              ? result.config.streamIdFormats
              : [],
          });
        }
      })
      .catch(() => {
        // Ignore abort or fetch errors; RTMP/RTMPS URLs still render from serverConfig.
      });
    return () => controller.abort();
  }, []);

  const streamURLs: string[] = [];
  if (instanceUrl && Number(rtmpServerPort) > 0) {
    streamURLs.push(generateStreamURL('rtmp', instanceUrl, rtmpServerPort));
  }
  if (instanceUrl && srtConfig?.enabled && srtConfig.port > 0) {
    streamURLs.push(
      generateStreamURL('srt', instanceUrl, srtConfig.port, srtConfig.streamIdFormats),
    );
  }
  if (instanceUrl && Number(rtmpsServerPort) > 0) {
    streamURLs.push(generateStreamURL('rtmps', instanceUrl, rtmpsServerPort));
  }

  const data = [
    {
      icon: <BookTwoTone twoToneColor="#6f42c1" />,
      title: t('Use your broadcasting software'),
      content: (
        <div>
          <a
            href="https://owncast.online/docs/broadcasting/?source=admin"
            target="_blank"
            rel="noopener noreferrer"
          >
            {t(
              'Learn how to point your existing software to your new server and start streaming your content.',
            )}
          </a>
          <div className="stream-info-container">
            <Text strong className="stream-info-label">
              {t('Streaming URL:')}
            </Text>
            {streamURLs.map((url, index) => (
              <Paragraph
                key={url}
                className="stream-info-box"
                style={index < streamURLs.length - 1 ? { marginBottom: 4 } : undefined}
                copyable
              >
                {url}
              </Paragraph>
            ))}
            <Text strong className="stream-info-label">
              {t('Streaming Keys:')}
            </Text>
            <Text strong className="stream-info-box">
              {!streamKeyOverridden ? (
                <Link href="/admin/config/server"> {t('View')} </Link>
              ) : (
                <span style={{ paddingLeft: '10px', fontWeight: 'normal' }}>
                  {t('Overridden via command line.')}
                </span>
              )}
            </Text>
          </div>
        </div>
      ),
    },
    {
      icon: <PlaySquareTwoTone twoToneColor="#f9826c" />,
      title: t('Embed your video onto other sites'),
      content: (
        <div>
          <a
            href="https://owncast.online/docs/embed?source=admin"
            target="_blank"
            rel="noopener noreferrer"
          >
            {t('Learn how you can add your Owncast stream to other sites you control.')}
          </a>
        </div>
      ),
    },
  ];

  if (!config?.chatDisabled) {
    data.push({
      icon: <MessageTwoTone twoToneColor="#0366d6" />,
      title: t('Chat is disabled'),
      content: <span>{t('Chat will continue to be disabled until you begin a live stream.')}</span>,
    });
  }

  if (!config?.yp?.enabled) {
    data.push({
      icon: <ProfileTwoTone twoToneColor="#D18BFE" />,
      title: t('Find an audience on the Owncast Directory'),
      content: (
        <div>
          {t('List yourself in the Owncast Directory and show off your stream. Enable it in')}{' '}
          <Link href="/admin/config/general/">{t('settings.')}</Link>
        </div>
      ),
    });
  }

  if (!config?.federation?.enabled) {
    data.push({
      icon: <img alt="fediverse" width="20px" src="/img/fediverse-color.png" />,
      title: t('Add your Owncast instance to the Fediverse'),
      content: (
        <div>
          <Link href="/admin/config-federation/">{t('Enable Owncast social features')}</Link>{' '}
          {t(
            'to have your instance join the Fediverse, allowing people to follow, share and engage with your live stream.',
          )}
        </div>
      ),
    });
  }

  return (
    <>
      <Row>
        <Col span={12} offset={6}>
          <div className="offline-intro">
            <span className="logo">
              <OwncastLogo variant="simple" />
            </span>
            <div>
              <Title level={2}>{t('No stream is active')}</Title>
              <p>{t('You should start one.')}</p>
            </div>
          </div>
        </Col>
      </Row>
      <Row gutter={[16, 16]} className="offline-content">
        <Col span={12} xs={24} sm={24} md={24} lg={12} className="list-section">
          {data.map(item => (
            <Card key={item.title} size="small" bordered={false}>
              <Meta avatar={item.icon} title={item.title} description={item.content} />
            </Card>
          ))}
        </Col>
        <Col span={12} xs={24} sm={24} md={24} lg={12}>
          <NewsFeed />
        </Col>
      </Row>
      <LogTable logs={logs} initialPageSize={5} />
    </>
  );
};
