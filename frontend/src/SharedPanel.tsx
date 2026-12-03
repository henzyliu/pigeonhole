import {UIEvent, useEffect, useRef, useState} from 'react';
import Avatar from './Avatar';
import {errorText, formatTime, Go, inbox} from './api';
import {displayURL, openLink, splitLinks} from './links';
import MediaViewer from './MediaViewer';
import {useCloseOnEscape} from './shortcuts';

type SharedKind = 'media' | 'files' | 'links';
type Kind = SharedKind | 'members';

const TABS: {id: Kind; label: string}[] = [
    {id: 'media', label: 'Media'},
    {id: 'files', label: 'Files'},
    {id: 'links', label: 'Links'},
];
const GROUP_TABS = [...TABS, {id: 'members' as Kind, label: 'Members'}];

// Must match SharedPageSize in Go.
const PAGE = 60;

// The Shared panel: everything exchanged in a chat, by kind, newest first.
// Photos open in the viewer; files open in their app; links in the
// browser, and anything can be shown where it was sent. Groups also list
// who's in them.
export default function SharedPanel(props: {
    chat: inbox.Chat;
    onShowInChat: (eventId: string) => void;
    onOpenChat: (roomId: string) => void;
    onClose: () => void;
}) {
    const [kind, setKind] = useState<Kind>('media');
    const [items, setItems] = useState<inbox.Message[] | null>(null);
    const [hasMore, setHasMore] = useState(false);
    const [loading, setLoading] = useState(false);
    const [error, setError] = useState('');
    const [viewing, setViewing] = useState(-1);
    const loadRef = useRef(0);
    useCloseOnEscape(viewing < 0 ? props.onClose : () => {});

    const load = async (offset: number) => {
        const load = offset === 0 ? ++loadRef.current : loadRef.current;
        setLoading(true);
        setError('');
        try {
            const page = await Go.ChatShared(props.chat.roomId, kind, offset) ?? [];
            if (load !== loadRef.current) return;
            setItems(prev => offset === 0 || !prev ? page : [...prev, ...page]);
            setHasMore(page.length >= PAGE);
        } catch (e) {
            if (load === loadRef.current) setError(errorText(e));
        } finally {
            if (load === loadRef.current) setLoading(false);
        }
    };

    useEffect(() => {
        setItems(null);
        setError('');
        if (kind === 'members') loadRef.current++; // drop whatever was loading
        else load(0);
    }, [kind, props.chat.roomId]);

    const onScroll = (e: UIEvent<HTMLDivElement>) => {
        const el = e.currentTarget;
        if (kind !== 'members' && !loading && hasMore && el.scrollHeight - el.scrollTop - el.clientHeight < 300) load(items?.length ?? 0);
    };

    const media = kind === 'media' ? (items ?? []).filter(m => m.mediaUrl) : [];
    const empty = kind === 'members' ? '' : {media: 'No photos or videos yet.', files: 'No files yet.', links: 'No links yet.'}[kind];

    return (
        <aside className="shared-panel" aria-label="Shared in this chat">
            <div className="shared-header">
                <h2>Shared</h2>
                <button className="icon-button" title="Close (Esc)" aria-label="Close" onClick={props.onClose}>✕</button>
            </div>
            <div className="tabs" role="tablist">
                {(props.chat.isDm ? TABS : GROUP_TABS).map(t => (
                    <button key={t.id} role="tab" aria-selected={kind === t.id}
                            className={`tab ${kind === t.id ? 'active' : ''}`} onClick={() => setKind(t.id)}>
                        <span className="tab-label">{t.label}</span>
                    </button>
                ))}
            </div>
            {error && <div className="banner error">{error}</div>}
            <div className="shared-body" onScroll={onScroll}>
                {kind !== 'members' && items === null && !error && <p className="muted shared-note">Loading…</p>}
                {items?.length === 0 && <p className="muted shared-note">{empty}</p>}

                {kind === 'media' && media.length > 0 && (
                    <div className="shared-grid">
                        {media.map((m, i) => (
                            <button key={m.eventId} className="shared-tile" title={`${m.isMe ? 'You' : m.senderName}, ${formatTime(m.ts)}`}
                                    onClick={() => setViewing(i)}>
                                {m.kind === 'video'
                                    ? (m.thumbnail
                                        ? <img src={m.thumbnail} alt="" loading="lazy"/>
                                        : <video src={m.mediaUrl} preload="metadata" muted/>)
                                    : <img src={m.mediaUrl} alt={m.fileName} loading="lazy"/>}
                                {m.kind === 'video' && <span className="shared-play" aria-hidden="true">▶</span>}
                            </button>
                        ))}
                    </div>
                )}

                {kind === 'files' && items?.map(m => (
                    <div key={m.eventId} className="shared-row">
                        <button className="shared-row-main" onClick={() => Go.OpenMedia(m.mediaUrl, m.fileName).catch(e => setError(errorText(e)))}>
                            <span className="shared-icon" aria-hidden="true">{m.kind === 'audio' ? '🎤' : '📎'}</span>
                            <span className="shared-text">
                                <span className="shared-title">{m.kind === 'audio' && !m.fileName ? 'Voice message' : m.fileName || 'File'}</span>
                                <span className="shared-meta">{m.isMe ? 'You' : m.senderName} · {formatTime(m.ts)}</span>
                            </span>
                        </button>
                        <button className="link shared-jump" onClick={() => props.onShowInChat(m.eventId)}>Show in chat</button>
                    </div>
                ))}

                {kind === 'links' && items?.flatMap(m => splitLinks(m.body).filter(s => s.url).map((s, i) => (
                    <div key={m.eventId + i} className="shared-row">
                        <button className="shared-row-main" title={s.url} onClick={() => openLink(s.url!)}>
                            <span className="shared-icon" aria-hidden="true">🔗</span>
                            <span className="shared-text">
                                <span className="shared-title">{m.previews?.find(p => p.url === s.url)?.title || displayURL(s.url!)}</span>
                                <span className="shared-meta">{m.isMe ? 'You' : m.senderName} · {formatTime(m.ts)}</span>
                            </span>
                        </button>
                        <button className="link shared-jump" onClick={() => props.onShowInChat(m.eventId)}>Show in chat</button>
                    </div>
                )))}

                {kind === 'members' && <Members chat={props.chat} onOpenChat={props.onOpenChat} onError={setError}/>}

                {kind !== 'members' && loading && items !== null && <p className="muted shared-note">Loading…</p>}
            </div>
            {viewing >= 0 && media[viewing] && (
                <MediaViewer items={media} index={viewing} onIndex={setViewing} onClose={() => setViewing(-1)}/>
            )}
        </aside>
    );
}

// Who's in a group: you, then everyone else by name.
function Members(props: {chat: inbox.Chat; onOpenChat: (roomId: string) => void; onError: (error: string) => void}) {
    const {chat} = props;
    const [members, setMembers] = useState<inbox.Member[] | null>(null);
    const [opening, setOpening] = useState('');

    useEffect(() => {
        let stale = false;
        Go.GroupMembers(chat.roomId)
            .then(m => !stale && setMembers(m ?? []))
            .catch(e => !stale && props.onError(errorText(e)));
        return () => {
            stale = true;
        };
    }, [chat.roomId]);

    const open = async (m: inbox.Member) => {
        setOpening(m.userId);
        props.onError('');
        try {
            props.onOpenChat(await Go.OpenMemberChat(chat.roomId, m.userId));
        } catch (e) {
            props.onError(errorText(e));
        } finally {
            setOpening('');
        }
    };

    if (members === null) return <p className="muted shared-note">Loading…</p>;
    const total = members.length + 1;
    return <>
        <p className="muted member-count">{total} {total === 1 ? 'person' : 'people'}</p>
        <div className="member-row">
            <Avatar name="You" size={36}/>
            <span className="person-name">You</span>
        </div>
        {members.map(m => {
            const who = <>
                <Avatar name={m.name} src={m.avatar} size={36} presence={m.presence}/>
                <span className="person-name" title={m.name}>{m.name}</span>
            </>;
            return m.canMessage
                ? <button key={m.userId} className={`member-row ${opening === m.userId ? 'opening' : ''}`} disabled={!!opening} onClick={() => open(m)}>
                    {who}
                    <span className="muted person-action">{opening === m.userId ? 'Opening…' : 'Message'}</span>
                </button>
                : <div key={m.userId} className="member-row">{who}</div>;
        })}
    </>;
}
