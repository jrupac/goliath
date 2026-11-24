import {
  ReactElement,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
// Import CJS package with a fallback for Vite 8's stricter CJS interop.
// When the `legacy.inconsistentCjsInterop` flag is eventually removed,
// this pattern continues to work without changes.
import * as ReactListModule from 'react-list';
const ReactList = ReactListModule.default || ReactListModule;
import type ReactListType from 'react-list';
import { animateScroll } from 'react-scroll';
import {
  MarkState,
  NavigationDirection,
  SelectionKey,
  SelectionType,
} from '../utils/types';
import {
  Container,
  Grid,
  IconButton,
  Stack,
  Tooltip,
  Typography,
} from '@mui/material';
import ArticleCard from './ArticleCard';
import ArticleListEntry from './ArticleListEntry';
import NewArticleNote from './NewArticleNote';
import { Keybindings, getTinykeysSequence } from '../utils/keybindings';
import { useOverlayScrollbar } from '../utils/useOverlayScrollbar';
import { useSwipeNavigate } from '../utils/useSwipeNavigate';
import { ArticlePeek } from './NextArticlePreview';
import { keybindRegistry } from '../utils/keybindRegistry';
import DoneAllRounded from '@mui/icons-material/DoneAllRounded';
import ViewSidebarTwoToneIcon from '@mui/icons-material/ViewSidebarTwoTone';

import { ArticleId, ArticleView } from '../models/article';
import { FolderId } from '../models/folder';
import ExpandLessTwoToneIcon from '@mui/icons-material/ExpandLessTwoTone';
import ExpandMoreTwoToneIcon from '@mui/icons-material/ExpandMoreTwoTone';
import DoneAllTwoTone from '@mui/icons-material/DoneAllTwoTone';
import HotelClassTwoTone from '@mui/icons-material/HotelClassTwoTone';
import HotelClassRounded from '@mui/icons-material/HotelClassRounded';
import { FaviconCls, FeedId } from '../models/feed';
import { FetchAPI } from '../api/interface';
import { extractText } from '../utils/helpers';

export interface ArticleListProps {
  fetchApi: FetchAPI;
  handleUpdateArticleParsed: (
    articleId: ArticleId,
    feedId: FeedId,
    folderId: FolderId,
    parsed: string
  ) => void;
  articleEntriesCls: ArticleView[];
  faviconMap: Map<FeedId, FaviconCls>;
  selectionKey: SelectionKey;
  selectionType: SelectionType;
  // Bumped by each refresh. The stream it lands on is often the one already
  // shown, so the selection key alone cannot say that the list should go back
  // to the top of a rebuilt stream.
  refreshNonce?: number;
  // How many articles the last refresh brought in, or null before there has
  // been one, together with whether that report is still current.
  newArticleCount?: number | null;
  newArticleNoteShown?: boolean;
  selectAllCallback: () => void;
  selectUnreadCallback: () => void;
  handleMark: (
    mark: MarkState,
    entity: SelectionKey,
    type: SelectionType
  ) => void;
  buildTimestamp: string;
  buildHash: string;
  threshold?: number;
  navigateToAdjacentEntry?: (direction: NavigationDirection) => void;
  modalOpen?: boolean;
  clearReadCallback?: (selectedArticleId: ArticleId | null) => void;
  selectSavedCallback?: () => void;
  isMobile: boolean;
  isTabletPortrait: boolean;
  isTabletLandscape: boolean;
  mobilePane: 'list' | 'card';
  tabletShowFeedList: boolean;
  onMobileNavigate: (pane: 'list' | 'card') => void;
  onArticleSelect: () => void;
  openDrawer: () => void;
  // The sidebar comes in over the list rather than from behind it, so the
  // gesture hands its distance up rather than moving anything itself.
  onSidebarCarry?: (offset: number) => void;
  onSidebarCarryEnd?: (committed: boolean) => void;
  selectionTitle: string;
  // Whether a newly deployed build is waiting to be taken. On a narrow
  // layout the sidebar is unmounted while closed, so the button that opens it
  // carries the mark that would otherwise sit on the account control.
  updatePending?: boolean;
}

const ArticleList = ({
  fetchApi,
  handleUpdateArticleParsed,
  articleEntriesCls,
  faviconMap,
  selectionKey,
  selectionType,
  refreshNonce = 0,
  newArticleCount = null,
  newArticleNoteShown = false,
  selectAllCallback,
  selectUnreadCallback,
  selectSavedCallback,
  handleMark,
  buildTimestamp,
  buildHash,
  threshold = 500,
  navigateToAdjacentEntry,
  modalOpen = false,
  clearReadCallback,
  isMobile,
  isTabletPortrait,
  mobilePane,
  tabletShowFeedList,
  onMobileNavigate,
  onArticleSelect,
  openDrawer,
  onSidebarCarry,
  onSidebarCarryEnd,
  selectionTitle,
  updatePending = false,
}: ArticleListProps) => {
  // Set while the card is being carried sideways. The list is behind it and
  // has to be on screen for the whole of the gesture, not put there when the
  // finger lifts.
  const [backSliding, setBackSliding] = useState(false);

  const showListMobileLayout =
    isMobile || (isTabletPortrait && !tabletShowFeedList);

  // Which of the two panes this layout shows. A phone shows one at a time;
  // tablet portrait swaps the whole width between them; anything wider shows
  // both. Tablet portrait also widens the list, since it is then the only
  // pane rather than a column beside a reading pane.
  const hideArticleList =
    (isMobile && mobilePane !== 'list') ||
    (isTabletPortrait && !tabletShowFeedList);
  const hideArticleCard =
    (isMobile && mobilePane !== 'card') ||
    (isTabletPortrait && tabletShowFeedList);
  const articleListColumnClasses = [
    'GoliathArticleListColumn',
    isTabletPortrait && tabletShowFeedList && 'GoliathArticleListColumnWide',
    hideArticleList && !backSliding && 'GoliathPaneHidden',
  ]
    .filter(Boolean)
    .join(' ');
  const articleOuterClasses = hideArticleCard
    ? 'GoliathSplitViewArticleOuter GoliathPaneHidden'
    : 'GoliathSplitViewArticleOuter';

  const listRef = useRef<ReactListType | null>(null);

  // The list's scrollbar is drawn as an overlay rather than natively, so that
  // its header can be full-bleed and the thumb can start below it instead of
  // sitting behind it — see useOverlayScrollbar.
  const listScrollRef = useRef<HTMLDivElement | null>(null);
  const listContentRef = useRef<HTMLDivElement | null>(null);
  const listHeaderRef = useRef<HTMLDivElement | null>(null);
  const {
    railRef: listRailRef,
    thumbRef: listThumbRef,
    onRailPointerDown: onListRailPointerDown,
    onThumbPointerDown: onListThumbPointerDown,
  } = useOverlayScrollbar(listScrollRef, listContentRef, listHeaderRef);

  // The list is the second rung of the hierarchy, and a sideways gesture on
  // it brings the feed tree in. The tree is over the list rather than behind
  // it, so the distance goes up to whoever owns the sidebar and the list
  // itself holds still. There is no sequence to pull through here: above and
  // below the list is the list.
  const listColumnRef = useRef<HTMLDivElement | null>(null);
  useSwipeNavigate(listScrollRef, listColumnRef, {
    enabled: showListMobileLayout,
    onCarry: onSidebarCarry,
    onCarryEnd: onSidebarCarryEnd,
  });

  const [selectedArticleId, setSelectedArticleId] = useState<ArticleId | null>(
    null
  );
  const [showPreviews, setShowPreviews] = useState<boolean>(true);
  const [smoothScroll, setSmoothScroll] = useState<boolean>(true);

  // Unique key for ReactList so it remounts on selection change -- and on a
  // refresh, which rebuilds the stream under an unchanged selection --
  // resetting its internal scroll position.
  const reactListKey = `${selectionType}-${
    Array.isArray(selectionKey) ? selectionKey.join('-') : selectionKey
  }-${refreshNonce}`;

  const scrollIndex = useMemo(() => {
    // If no article is selected, or the list is empty, default to the top.
    if (!selectedArticleId || articleEntriesCls.length === 0) {
      return 0;
    }
    const index = articleEntriesCls.findIndex(
      (a) => a.id === selectedArticleId
    );
    // If the selected article is not in the new list, default to the top.
    return index === -1 ? 0 : index;
  }, [selectedArticleId, articleEntriesCls]);

  const handleClickArticle = useCallback(
    (articleId: ArticleId) => {
      setSelectedArticleId(articleId);
      if (isMobile) {
        onMobileNavigate('card');
      }
      onArticleSelect();
    },
    [isMobile, onMobileNavigate, onArticleSelect]
  );

  const handleMarkAllRead = useCallback(() => {
    handleMark(MarkState.Read, selectionKey, selectionType);
  }, [handleMark, selectionKey, selectionType]);

  const handleMarkArticleRead = useCallback(
    (index: number) => {
      if (selectionType === SelectionType.Saved) {
        return;
      }
      if (index >= 0 && index <= articleEntriesCls.length - 1) {
        const articleView: ArticleView = articleEntriesCls[index];
        if (articleView && !articleView.isRead) {
          handleMark(
            MarkState.Read,
            [articleView.id, articleView.feedId, articleView.folderId],
            SelectionType.Article
          );
        }
      }
    },
    [articleEntriesCls, handleMark, selectionType]
  );

  const handleToggleArticleSave = useCallback(
    (id: ArticleId) => {
      const articleView = articleEntriesCls.find((a) => a.id === id);
      if (!articleView) return;
      const newState = articleView.isSaved
        ? MarkState.Unsaved
        : MarkState.Saved;
      handleMark(
        newState,
        [articleView.id, articleView.feedId, articleView.folderId],
        SelectionType.Article
      );
    },
    [articleEntriesCls, handleMark]
  );

  const handleMarkAllSavedToggle = useCallback(() => {
    const anySaved = articleEntriesCls.some((a) => a.isSaved);
    const newState = anySaved ? MarkState.Unsaved : MarkState.Saved;
    handleMark(newState, selectionKey, selectionType);
  }, [handleMark, selectionKey, selectionType, articleEntriesCls]);

  const handleToggleArticleRead = useCallback(
    (id: ArticleId) => {
      const articleView = articleEntriesCls.find((a) => a.id === id);
      if (!articleView) return;
      const newState = articleView.isRead ? MarkState.Unread : MarkState.Read;
      handleMark(
        newState,
        [articleView.id, articleView.feedId, articleView.folderId],
        SelectionType.Article
      );
    },
    [articleEntriesCls, handleMark]
  );

  const handleSelectByIndex = useCallback(
    (index: number) => {
      const newIndex = Math.max(
        0,
        Math.min(index, articleEntriesCls.length - 1)
      );

      const newSelectedArticle = articleEntriesCls[newIndex];
      if (newSelectedArticle) {
        setSelectedArticleId(newSelectedArticle.id);
      }
    },
    [articleEntriesCls]
  );

  const handleScrollUp = useCallback(() => {
    if (scrollIndex <= 0) {
      navigateToAdjacentEntry?.(NavigationDirection.Prev);
      return;
    }
    handleSelectByIndex(scrollIndex - 1);
  }, [handleSelectByIndex, scrollIndex, navigateToAdjacentEntry]);

  const handleScrollDown = useCallback(
    (options?: { markRead?: boolean }) => {
      if (options?.markRead !== false) {
        handleMarkArticleRead(scrollIndex);
      }
      if (scrollIndex >= articleEntriesCls.length - 1) {
        navigateToAdjacentEntry?.(NavigationDirection.Next);
        return;
      }
      handleSelectByIndex(scrollIndex + 1);
    },
    [
      handleMarkArticleRead,
      handleSelectByIndex,
      scrollIndex,
      navigateToAdjacentEntry,
      articleEntriesCls.length,
    ]
  );

  const handleOpenArticle = useCallback(
    (index: number) => {
      // If opening an article when no article is selected, default to opening
      // the first article.
      index = Math.max(0, index);

      // If the index is beyond the end of the list, do nothing.
      if (index > articleEntriesCls.length - 1) {
        return;
      }

      const articleView = articleEntriesCls[index];
      if (articleView && articleView.url) {
        window.open(articleView.url, '_blank');
        handleMarkArticleRead(index);
      }

      // This only has an effect if no article is selected. In which case it's
      // treated as a scroll to the first article.
      handleSelectByIndex(index);
    },
    [handleMarkArticleRead, handleSelectByIndex, articleEntriesCls]
  );

  // Latest handler implementations, rebuilt every render so each closure sees
  // current props and state.
  const articleListHandlers: Record<string, () => void> = {
    scrollDown: () => handleScrollDown({ markRead: true }),
    scrollUp: handleScrollUp,
    scrollDownNoRead: () => handleScrollDown({ markRead: false }),
    openInTab: () => handleOpenArticle(scrollIndex),
    togglePreviews: () => setShowPreviews((prev) => !prev),
    toggleSmoothScroll: () => setSmoothScroll((prev) => !prev),
    goAll: selectAllCallback,
    goUnread: selectUnreadCallback,
    markAllRead: handleMarkAllRead,
    clearRead: () => {
      if (
        selectionType === SelectionType.Unread ||
        selectionType === SelectionType.Folder ||
        selectionType === SelectionType.Feed ||
        selectionType === SelectionType.Saved
      ) {
        const activeId = articleEntriesCls[scrollIndex]?.id ?? null;
        clearReadCallback?.(activeId);
      }
    },
    toggleSave: () => {
      const selectedArticle = articleEntriesCls[scrollIndex];
      if (selectedArticle) {
        handleToggleArticleSave(selectedArticle.id);
      }
    },
    goSaved: () => {
      selectSavedCallback?.();
    },
  };

  // The keybinding effect below registers once and dispatches through this
  // ref, so the ref needs the newest closures without re-registering on every
  // render. Writing it during render is a render side effect that React does
  // not guarantee is safe (react(refs)); updating it in an effect with no
  // dependency array refreshes it after every commit, which is still before
  // any key event can dispatch through it.
  const articleListHandlersRef = useRef(articleListHandlers);
  useEffect(() => {
    articleListHandlersRef.current = articleListHandlers;
  });

  useEffect(() => {
    if (modalOpen) {
      keybindRegistry.unregister('articleList');
      return;
    }

    const keymap: Record<string, (event: KeyboardEvent) => void> = {};
    Keybindings.articleList.forEach((kb) => {
      const sequence = getTinykeysSequence(kb);
      keymap[sequence] = (event: KeyboardEvent) => {
        const handler = articleListHandlersRef.current[kb.handlerKey];
        if (handler) {
          event.preventDefault();
          handler();
        }
      };
    });

    keybindRegistry.register('articleList', keymap);

    return () => {
      keybindRegistry.unregister('articleList');
    };
  }, [modalOpen]);

  // When the selection changes, move to the first article of the new stream.
  //
  // Adjusting state during render rather than in an effect: React re-runs this
  // component immediately with the new value and commits only once, so the
  // intermediate frame — new stream, previous stream's selected article — is
  // never rendered. The effect version committed that frame first and then
  // corrected it. selectionType decides All-stream from Unread-stream
  // behaviour.
  const [prevSelectionKey, setPrevSelectionKey] =
    useState<SelectionKey>(selectionKey);
  const [prevRefreshNonce, setPrevRefreshNonce] =
    useState<number>(refreshNonce);
  if (selectionKey !== prevSelectionKey || refreshNonce !== prevRefreshNonce) {
    setPrevSelectionKey(selectionKey);
    setPrevRefreshNonce(refreshNonce);

    let nextSelectedId: ArticleId | null = null;
    if (selectionType === SelectionType.All) {
      // "All" stream: select the first article in the list.
      nextSelectedId =
        articleEntriesCls.length > 0 ? articleEntriesCls[0].id : null;
    } else {
      const firstUnreadArticle = articleEntriesCls.find(
        (article) => !article.isRead
      );
      // Fall back to the top when everything is read, and to nothing when the
      // list is empty.
      nextSelectedId = firstUnreadArticle
        ? firstUnreadArticle.id
        : articleEntriesCls.length > 0
          ? articleEntriesCls[0].id
          : null;
    }
    setSelectedArticleId(nextSelectedId);
  }

  const renderArticleListEntry = useCallback(
    (index: number): ReactElement => {
      const articleView: ArticleView = articleEntriesCls[index];

      // Defensive check, though ReactList should only call with valid indices
      if (!articleView) {
        // This should ideally not happen if the length is managed correctly
        return <></>;
      }

      return (
        <ArticleListEntry
          key={articleView.id}
          articleView={articleView}
          favicon={faviconMap.get(articleView.feedId)}
          feedTitle={articleView.feedTitle}
          feedId={articleView.feedId}
          selected={index === scrollIndex}
          isLast={index === articleEntriesCls.length - 1}
          showPreviews={showPreviews}
          onSelect={handleClickArticle}
          onToggleRead={handleToggleArticleRead}
          selectionType={selectionType}
          onToggleSave={handleToggleArticleSave}
        />
      );
    },
    [
      articleEntriesCls,
      scrollIndex,
      showPreviews,
      faviconMap,
      handleClickArticle,
      handleToggleArticleRead,
      handleToggleArticleSave,
      selectionType,
    ]
  );

  const handleMounted = useCallback((list: ReactListType | null) => {
    listRef.current = list;
  }, []);

  useEffect(() => {
    if (listRef.current && articleEntriesCls.length > 0) {
      // Animate scrolling using technique described by react-list author here:
      // https://github.com/coderiety/react-list/issues/79
      // @ts-ignore
      const scrollPos = listRef.current.getSpaceBefore(scrollIndex);

      // The scrolling container is not trivial to figure out, but `react-list`
      // has already done the work to figure it out, so use it directly.
      const doScroll = () => {
        // @ts-ignore
        if (!listRef.current?.scrollParent) return;
        if (smoothScroll) {
          animateScroll.scrollTo(scrollPos, {
            // @ts-ignore
            container: listRef.current.scrollParent,
            isDynamic: false,
            smooth: 'linear',
            duration: 100,
          });
        } else {
          // @ts-ignore
          listRef.current.scrollParent.scrollTo({
            top: scrollPos,
            behavior: 'instant',
          });
        }
      };

      // Defer the scroll to the next animation frame so react-list
      // recalculates positions after the articles array changes.
      requestAnimationFrame(doScroll);
    }
  }, [scrollIndex, smoothScroll, articleEntriesCls.length, selectionType]);

  // Where the feed list lives on a narrow layout: the drawer is unmounted
  // while closed, so this button is the only way back to it. Both the
  // populated list and the empty state need it, and neither has anywhere else
  // to put it.
  const renderMobileListBar = () => (
    <>
      <IconButton
        aria-label={
          updatePending ? 'Show feed list, new version ready' : 'Show feed list'
        }
        onClick={openDrawer}
        className={
          updatePending
            ? 'GoliathButton GoliathActionBarLeadIcon GoliathButtonMarked'
            : 'GoliathButton GoliathActionBarLeadIcon'
        }
        size="small"
      >
        <ViewSidebarTwoToneIcon />
      </IconButton>
      <Typography variant="subtitle1" className="GoliathArticleListTitleText">
        {selectionTitle}
      </Typography>
      <NewArticleNote count={newArticleCount} shown={newArticleNoteShown} />
    </>
  );

  const renderEmpty = () => (
    <Container fixed className="GoliathArticleListContainer">
      {showListMobileLayout && (
        <div className="GoliathSplitViewArticleListActionBar">
          {renderMobileListBar()}
        </div>
      )}
      <div className="GoliathArticleListEmpty">
        {/* An empty stream has no action bar to report into, and it is the
            one case where a refresh that found nothing is worth saying out
            loud -- the pane looks the same either way. */}
        {!showListMobileLayout && (
          <div className="GoliathArticleListEmptyNote">
            <NewArticleNote
              count={newArticleCount}
              shown={newArticleNoteShown}
            />
          </div>
        )}
        {selectionType === SelectionType.Saved ? (
          <HotelClassRounded className="GoliathArticleListEmptyIcon" />
        ) : (
          <DoneAllRounded className="GoliathArticleListEmptyIcon" />
        )}
        <div className="GoliathFooter">
          Goliath RSS
          <br />
          Built at: {buildTimestamp}
          <br />
          {buildHash}
        </div>
      </div>
    </Container>
  );

  if (articleEntriesCls.length === 0) {
    return renderEmpty();
  } else {
    const articles = articleEntriesCls;
    // The scrollIndex is now derived and memoized, but we still need to
    // guard against it being out of bounds during a brief render cycle.
    const renderIndex = Math.min(scrollIndex, articles.length - 1);
    const articleView = articles[renderIndex];
    const peekAt = (index: number): ArticlePeek | undefined => {
      const entry = articles[index];
      if (entry === undefined) {
        return undefined;
      }
      return {
        feedId: entry.feedId,
        feedTitle: entry.feedTitle,
        favicon: faviconMap.get(entry.feedId)?.GetFavicon() || '',
        title: extractText(entry.title) ?? '',
      };
    };

    if (!articleView) {
      return renderEmpty();
    }

    return (
      <Container
        maxWidth={false}
        className="GoliathSplitViewArticleListContainer"
      >
        <Grid
          container
          wrap="nowrap"
          size="grow"
          className={backSliding ? 'GoliathSwipeRevealing' : undefined}
        >
          <Stack className={articleListColumnClasses} ref={listColumnRef}>
            <div
              className="GoliathSplitViewArticleListActionBar"
              ref={listHeaderRef}
            >
              {showListMobileLayout ? (
                renderMobileListBar()
              ) : (
                <>
                  {selectionType === SelectionType.Saved ? (
                    <Tooltip
                      title={
                        articleEntriesCls.some((a) => a.isSaved)
                          ? 'Unsave all'
                          : 'Save all'
                      }
                    >
                      <IconButton
                        aria-label="mark all as unsaved"
                        onClick={() => handleMarkAllSavedToggle()}
                        className="GoliathButton"
                        size="small"
                      >
                        <HotelClassTwoTone />
                      </IconButton>
                    </Tooltip>
                  ) : (
                    <Tooltip title="Mark all as read">
                      <IconButton
                        aria-label="mark all as read"
                        onClick={() => handleMarkAllRead()}
                        className="GoliathButton"
                        size="small"
                      >
                        <DoneAllTwoTone />
                      </IconButton>
                    </Tooltip>
                  )}
                  {/* What is being read, and then what the last refresh
                      brought into it. Both sit ahead of the spacer, so the
                      note arriving takes its width from the slack rather
                      than from the controls at either end. */}
                  <Typography
                    variant="subtitle1"
                    className="GoliathArticleListTitleText GoliathArticleListTitleInline"
                  >
                    {selectionTitle}
                  </Typography>
                  <NewArticleNote
                    count={newArticleCount}
                    shown={newArticleNoteShown}
                  />
                  <div className="GoliathActionBarSpacer"></div>
                  <Tooltip title="Scroll up">
                    <IconButton
                      aria-label="scroll up"
                      onClick={() => handleScrollUp()}
                      className="GoliathButton"
                      size="small"
                    >
                      <ExpandLessTwoToneIcon />
                    </IconButton>
                  </Tooltip>
                  <Tooltip title="Scroll down">
                    <IconButton
                      aria-label="scroll down"
                      onClick={() => handleScrollDown()}
                      className="GoliathButton"
                      size="small"
                    >
                      <ExpandMoreTwoToneIcon />
                    </IconButton>
                  </Tooltip>
                </>
              )}
            </div>
            <div className="GoliathSplitViewArticleListBox" ref={listScrollRef}>
              {/* Wraps the list purely to give the overlay scrollbar an
                  element whose height it can watch: react-list sizes this as
                  articles are added and removed, while the scroller itself
                  never changes size when that happens. */}
              <div ref={listContentRef}>
                <ReactList
                  key={reactListKey}
                  ref={handleMounted}
                  itemRenderer={renderArticleListEntry}
                  length={articles.length}
                  threshold={threshold}
                  useStaticSize={true}
                  type="uniform"
                />
              </div>
            </div>
            {/* Scrollbar for the container above. The rail spans the column,
                but its track starts below the header — see
                useOverlayScrollbar. Hidden until the first sync finds
                something to scroll. */}
            <div
              className="GoliathArticleScrollbar GoliathListScrollbar"
              ref={listRailRef}
              onPointerDown={onListRailPointerDown}
              aria-hidden="true"
              hidden
            >
              <div
                className="GoliathArticleScrollbarThumb"
                ref={listThumbRef}
                onPointerDown={onListThumbPointerDown}
              />
            </div>
            {showListMobileLayout && (
              <div className="GoliathMobileBottomBar">
                {selectionType !== SelectionType.Saved && (
                  <Tooltip title="Mark all as read">
                    <IconButton
                      aria-label="mark all as read"
                      onClick={() => handleMarkAllRead()}
                      className="GoliathButton"
                      size="small"
                    >
                      <DoneAllTwoTone />
                    </IconButton>
                  </Tooltip>
                )}
                <Tooltip title="Scroll up">
                  <IconButton
                    aria-label="scroll up"
                    onClick={() => handleScrollUp()}
                    className="GoliathButton"
                    size="small"
                  >
                    <ExpandLessTwoToneIcon />
                  </IconButton>
                </Tooltip>
                <Tooltip title="Scroll down">
                  <IconButton
                    aria-label="scroll down"
                    onClick={() => handleScrollDown()}
                    className="GoliathButton"
                    size="small"
                  >
                    <ExpandMoreTwoToneIcon />
                  </IconButton>
                </Tooltip>
              </div>
            )}
          </Stack>
          <Grid className={articleOuterClasses} size="grow">
            <div className="GoliathSplitViewArticleInner">
              {/* Deliberately not keyed by article id: that remounted the
                  entire card on every keypress. ArticleCard resets its own
                  per-article state instead. */}
              <ArticleCard
                fetchApi={fetchApi}
                handleUpdateArticleParsed={handleUpdateArticleParsed}
                article={articleView}
                title={articleView.feedTitle}
                favicon={faviconMap.get(articleView.feedId)}
                feedId={articleView.feedId}
                isSelected={true}
                onMarkArticleRead={() =>
                  handleToggleArticleRead(articleView.id)
                }
                onToggleSave={() => handleToggleArticleSave(articleView.id)}
                selectionType={selectionType}
                modalOpen={modalOpen}
                onBack={
                  isMobile
                    ? () => onMobileNavigate('list')
                    : isTabletPortrait && !tabletShowFeedList
                      ? openDrawer
                      : undefined
                }
                onPrev={
                  isMobile || (isTabletPortrait && !tabletShowFeedList)
                    ? handleScrollUp
                    : undefined
                }
                onNext={
                  isMobile || (isTabletPortrait && !tabletShowFeedList)
                    ? () => handleScrollDown({ markRead: true })
                    : undefined
                }
                nextPeek={peekAt(renderIndex + 1)}
                previousPeek={peekAt(renderIndex - 1)}
                onSlidingChange={setBackSliding}
                isMobile={isMobile}
                showMobileLayout={
                  isMobile || (isTabletPortrait && !tabletShowFeedList)
                }
              />
            </div>
          </Grid>
        </Grid>
      </Container>
    );
  }
};

export default ArticleList;
