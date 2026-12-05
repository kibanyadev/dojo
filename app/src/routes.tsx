import { Navigate, type RouteObject } from 'react-router';
import { App, CelebrateRoute, ExamRoute, InboxRoute, LabRoute, MachinesRoute, NotificationsRoute, PathRoute, PracticeRoute, QuizRoute, RecordRoute, SettingsRoute, SignInRoute, StartRoute, StartStepRoute, StoryRoute, TicketRoute, TodayRoute, WritingRoute, YourAIRoute } from './App';
import { PublicRecordPage } from './pages/PublicRecord';
import { AnalyticsLayout, type PageHandle } from './components/AnalyticsLayout';

const page = (pattern: string): PageHandle => ({ page: pattern });

// Every route that should get a page view declares its pattern in `handle`; the catch-all declares none.
export const routes: RouteObject[] = [
  {
    element: <AnalyticsLayout />,
    children: [
      { path: '/', element: <App /> },
      { path: '/today', element: <TodayRoute />, handle: page('/today') },
      { path: '/settings', element: <SettingsRoute />, handle: page('/settings') },
      { path: '/settings/machines', element: <MachinesRoute />, handle: page('/settings/machines') },
      { path: '/settings/notifications', element: <NotificationsRoute />, handle: page('/settings/notifications') },
      { path: '/settings/ai', element: <YourAIRoute />, handle: page('/settings/ai') },
      { path: '/path', element: <PathRoute />, handle: page('/path') },
      { path: '/record', element: <RecordRoute />, handle: page('/record') },
      { path: '/practice', element: <PracticeRoute />, handle: page('/practice') },
      { path: '/inbox', element: <InboxRoute />, handle: page('/inbox') },
      { path: '/celebrate/:id', element: <CelebrateRoute />, handle: page('/celebrate/:id') },
      { path: '/t/*', element: <TicketRoute />, handle: page('/t/*') },
      { path: '/exam/:role', element: <ExamRoute screen="rules" />, handle: page('/exam/:role') },
      { path: '/exam/:role/machine', element: <ExamRoute screen="machine" />, handle: page('/exam/:role/machine') },
      { path: '/exam/:role/day', element: <ExamRoute screen="day" />, handle: page('/exam/:role/day') },
      { path: '/exam/:role/result', element: <ExamRoute screen="result" />, handle: page('/exam/:role/result') },
      { path: '/lab', element: <LabRoute />, handle: page('/lab') },
      { path: '/story/*', element: <StoryRoute />, handle: page('/story/*') },
      { path: '/quiz/*', element: <QuizRoute />, handle: page('/quiz/*') },
      { path: '/w/*', element: <WritingRoute />, handle: page('/w/*') },
      { path: '/start', element: <StartRoute />, handle: page('/start') },
      { path: '/start/install', element: <StartStepRoute id="o2" />, handle: page('/start/install') },
      { path: '/start/doctor', element: <StartStepRoute id="o3" />, handle: page('/start/doctor') },
      { path: '/start/key', element: <StartStepRoute id="o4" />, handle: page('/start/key') },
      { path: '/start/first', element: <StartStepRoute id="o5" />, handle: page('/start/first') },
      { path: '/signin', element: <SignInRoute />, handle: page('/signin') },
      { path: '*', element: <Navigate to="/" replace /> },
    ],
  },
];

// The shared record lives at /r/:token, outside /app: no analytics layout, no session read, no page view.
export const publicRecordRoutes: RouteObject[] = [{ path: '/r/:token', element: <PublicRecordPage /> }];
