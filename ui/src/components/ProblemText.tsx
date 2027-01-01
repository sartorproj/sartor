import type { ClusterProblem } from '@/lib/clusterProblems';
import { ServerMessage } from './ServerMessage';

export const ProblemText = ({ problem: { text, server } }: { problem: ClusterProblem }) => (server ? <ServerMessage text={text} /> : text);
