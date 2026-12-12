import { createContext, useContext } from 'react';

export interface StepUpContextValue {
  /**
   * Opens the interactive Step-Up dialog and resolves true when recent strong verification succeeds.
   */
  readonly requestStepUp: () => Promise<boolean>;
  /**
   * Executes an action and automatically prompts for Step-Up (replaying once) if the server returns iam.step_up_required.
   */
  readonly runWithStepUp: <T>(action: () => Promise<T>) => Promise<T>;
}

const defaultStepUpContext: StepUpContextValue = {
  requestStepUp: () => Promise.resolve(false),
  runWithStepUp: (action) => action(),
};

export const StepUpContext = createContext<StepUpContextValue>(defaultStepUpContext);

export function useStepUp(): StepUpContextValue {
  return useContext(StepUpContext);
}
